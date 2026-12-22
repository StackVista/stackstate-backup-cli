package restore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-zookeeper/zk"
	"github.com/stackvista/stackstate-backup-cli/internal/clients/k8s"
	"github.com/stackvista/stackstate-backup-cli/internal/foundation/logger"
	"github.com/stackvista/stackstate-backup-cli/internal/orchestration/portforward"
	"github.com/stackvista/stackstate-backup-cli/internal/orchestration/scale"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	zkSessionTimeout = 2 * time.Second
	hbaseSelector    = "app.kubernetes.io/name=hbase"
	// HDFS and HBase flush and hand off regions on shutdown, which outlasts the generic pod timeout.
	hbaseTerminationTimeout = 10 * time.Minute
	hbaseReadyTimeout       = 15 * time.Minute
	hbaseReadyCheckInterval = 5 * time.Second
	hbaseIDZnode            = "/hbase/hbaseid"
	hbaseRSZnode            = "/hbase/rs"
	hbaseMetaZnode          = "/hbase/meta-region-server"
)

func deleteRecursive(ctx context.Context, zkConn *zk.Conn, path string, logger *logger.Logger) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped before deleting znode %s: %w", path, err)
	}
	children, _, err := zkConn.Children(path)
	switch {
	case errors.Is(err, zk.ErrNoNode):
		return nil
	case err != nil:
		logger.Warningf("Unable to list znode for %s: %v", path, err)
	default:
		for _, child := range children {
			if err := deleteRecursive(ctx, zkConn, path+"/"+child, logger); err != nil {
				return err
			}
		}
	}
	if err := zkConn.Delete(path, -1); err != nil && !errors.Is(err, zk.ErrNoNode) {
		return fmt.Errorf("failed to delete znode %s: %w", path, err)
	}
	return nil
}

func scaleDownHBase(ctx context.Context, k8sClient *k8s.Client, namespace string, logger *logger.Logger) error {
	logger.Println()
	logger.Infof("Scaling down HBase")
	if _, err := scale.ScaleDownWithTimeout(ctx, k8sClient, namespace, hbaseSelector, hbaseTerminationTimeout, logger); err != nil {
		return scaleUpHBaseAfterError(k8sClient, namespace, logger, err)
	}
	return nil
}

// WipePVCs deletes the HBase, HDFS and Tephra data and waits until HBase is serving again.
// An interrupt stops the waits so the callers' deferred scale-up and lock release still run.
func WipePVCs(ctx context.Context, k8sClient *k8s.Client, namespace, zkQuorum string, logger *logger.Logger) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if !strings.Contains(zkQuorum, "-stackgraph") {
		zkConn, closeZK, err := connectZookeeper(k8sClient, namespace, zkQuorum, logger)
		if err != nil {
			return err
		}
		defer closeZK()

		if err = scaleDownHBase(ctx, k8sClient, namespace, logger); err != nil {
			return err
		}

		logger.Println()
		logger.Infof("Removing HBase and Tephra nodes from Zookeeper")

		if err := deleteRecursive(ctx, zkConn, "/hbase", logger); err != nil {
			return scaleUpHBaseAfterError(k8sClient, namespace, logger, err)
		}
		if err := deleteRecursive(ctx, zkConn, "/tx.service", logger); err != nil {
			return scaleUpHBaseAfterError(k8sClient, namespace, logger, err)
		}

		logger.Successf("Removed nodes from Zookeeper")
	} else {
		if err := scaleDownHBase(ctx, k8sClient, namespace, logger); err != nil {
			return err
		}
	}

	pvcs, err := k8sClient.Clientset().CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: hbaseSelector,
	})
	if err != nil {
		return scaleUpHBaseAfterError(k8sClient, namespace, logger, fmt.Errorf("failed to list HBase PVCs (selector %s): %w", hbaseSelector, err))
	}

	logger.Println()
	logger.Infof("Deleting PVCs")
	for _, pvc := range pvcs.Items {
		if err := ctx.Err(); err != nil {
			return scaleUpHBaseAfterError(k8sClient, namespace, logger, fmt.Errorf("stopped before deleting PVC %s: %w", pvc.Name, err))
		}
		if err := k8sClient.DeletePVC(pvc.Namespace, pvc.Name); err != nil {
			return scaleUpHBaseAfterError(k8sClient, namespace, logger, fmt.Errorf("failed to delete PVC %s: %w", pvc.Name, err))
		}
		logger.Infof("  - %s", pvc.Name)
	}
	logger.Successf("Deleted PVCs")

	logger.Println()
	if err := scale.ScaleUpFromAnnotations(k8sClient, namespace, hbaseSelector, logger); err != nil {
		return fmt.Errorf("failed to scale up HBase after deleting PVCs: %w", err)
	}
	return waitForHBase(ctx, k8sClient, namespace, zkQuorum, logger)
}

// waitForHBase blocks until HBase can serve the restore job.
// Pod readiness is not enough: the Mono probe only checks the master info page, and the master
// publishes /hbase/hbaseid before any region server has registered or hbase:meta is assigned.
func waitForHBase(ctx context.Context, k8sClient *k8s.Client, namespace, zkQuorum string, logger *logger.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, hbaseReadyTimeout)
	defer cancel()

	if err := scale.WaitForReady(ctx, k8sClient, namespace, hbaseSelector, logger); err != nil {
		return fmt.Errorf("HBase did not become ready after deleting PVCs: %w", err)
	}

	// Mono runs Zookeeper inside the restarted pod, so connect only after it is ready.
	zkConn, closeZK, err := connectZookeeper(k8sClient, namespace, zkQuorum, logger)
	if err != nil {
		return err
	}
	defer closeZK()

	logger.Infof("Waiting for HBase to register its cluster ID, an open hbase:meta and a region server in Zookeeper...")
	ticker := time.NewTicker(hbaseReadyCheckInterval)
	defer ticker.Stop()
	for {
		missing, err := missingHBaseZnodes(zkConn)
		if err != nil {
			logger.Warningf("Unable to check HBase znodes: %v", err)
		} else if missing == "" {
			logger.Successf("HBase is ready")
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("HBase did not become ready after deleting PVCs, waiting for %s: %w", missing, ctx.Err())
		case <-ticker.C:
		}
	}
}

// missingHBaseZnodes returns what HBase has not registered in Zookeeper yet, or "" when it can serve requests.
func missingHBaseZnodes(zkConn *zk.Conn) (string, error) {
	exists, _, err := zkConn.Exists(hbaseIDZnode)
	if err != nil {
		return hbaseIDZnode, fmt.Errorf("failed to check znode %s: %w", hbaseIDZnode, err)
	}
	if !exists {
		return hbaseIDZnode, nil
	}
	data, _, err := zkConn.Get(hbaseMetaZnode)
	if errors.Is(err, zk.ErrNoNode) {
		return hbaseMetaZnode, nil
	}
	if err != nil {
		return hbaseMetaZnode, fmt.Errorf("failed to read znode %s: %w", hbaseMetaZnode, err)
	}
	open, err := metaRegionOpen(data)
	if err != nil {
		return hbaseMetaZnode, fmt.Errorf("failed to read znode %s: %w", hbaseMetaZnode, err)
	}
	if !open {
		return "hbase:meta to be OPEN in " + hbaseMetaZnode, nil
	}
	servers, _, err := zkConn.Children(hbaseRSZnode)
	if err != nil && !errors.Is(err, zk.ErrNoNode) {
		return hbaseRSZnode, fmt.Errorf("failed to list znode %s: %w", hbaseRSZnode, err)
	}
	if len(servers) == 0 {
		return "a region server under " + hbaseRSZnode, nil
	}
	return "", nil
}

func connectZookeeper(k8sClient *k8s.Client, namespace, zkQuorum string, logger *logger.Logger) (*zk.Conn, func(), error) {
	zkHost, zkPortStr, portSpecified := strings.Cut(zkQuorum, ":")
	port := 2181
	if portSpecified {
		if zkPort, err := strconv.Atoi(zkPortStr); err != nil {
			logger.Warningf("Unable to parse port %s, falling back to %d", zkPortStr, port)
		} else {
			port = zkPort
		}
	}
	pf, err := portforward.SetupPortForward(k8sClient, namespace, zkHost, port, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to port-forward to Zookeeper service %s:%d: %w", zkHost, port, err)
	}

	zkConn, _, err := zk.Connect([]string{fmt.Sprintf("localhost:%d", pf.LocalPort)}, zkSessionTimeout)
	if err != nil {
		close(pf.StopChan)
		return nil, nil, fmt.Errorf("failed to connect to Zookeeper service %s:%d: %w", zkHost, port, err)
	}
	return zkConn, func() {
		zkConn.Close()
		close(pf.StopChan)
	}, nil
}

// scaleUpHBaseAfterError runs on the k8s client's own background context, so an interrupt does not cancel recovery.
func scaleUpHBaseAfterError(k8sClient *k8s.Client, namespace string, logger *logger.Logger, cause error) error {
	if err := scale.ScaleUpFromAnnotations(k8sClient, namespace, hbaseSelector, logger); err != nil {
		logger.Warningf("Failed to scale up HBase: %v", err)
	}
	return cause
}
