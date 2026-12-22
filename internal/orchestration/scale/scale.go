package scale

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stackvista/stackstate-backup-cli/internal/clients/k8s"
	"github.com/stackvista/stackstate-backup-cli/internal/foundation/logger"
	"github.com/stackvista/stackstate-backup-cli/internal/orchestration/restorelock"
)

const podTerminationTimeout = 120 * time.Second

// Variables so tests can poll faster.
var (
	podTerminationCheckInterval = 2 * time.Second
	readinessCheckInterval      = 5 * time.Second
)

// ScaleDown scales down deployments matching the label selector and logs the results.
// It waits until no pod selected by any scaled workload remains.
//
//nolint:revive // Package name "scale" with function "ScaleDown" is intentionally verbose for clarity
func ScaleDown(k8sClient *k8s.Client, namespace, labelSelector string, log *logger.Logger) ([]k8s.AppsScale, error) {
	return ScaleDownWithTimeout(context.Background(), k8sClient, namespace, labelSelector, podTerminationTimeout, log)
}

// ScaleDownWithTimeout is ScaleDown with a caller-chosen limit on waiting for pods to terminate, which also stops when ctx is done.
//
//nolint:revive // Package name "scale" with function "ScaleDownWithTimeout" is intentionally verbose for clarity
func ScaleDownWithTimeout(ctx context.Context, k8sClient *k8s.Client, namespace, labelSelector string, terminationTimeout time.Duration, log *logger.Logger) ([]k8s.AppsScale, error) {
	log.Infof("Scaling down deployments (selector: %s)...", labelSelector)

	scaledDeployments, err := k8sClient.ScaleDownDeployments(namespace, labelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to scale down deployments: %w", err)
	}

	scaledApps := scaledDeployments

	scaledStatefulSets, err := k8sClient.ScaleDownStatefulSets(namespace, labelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to scale down statefulsets: %w", err)
	}

	scaledApps = append(scaledApps, scaledStatefulSets...)

	if len(scaledApps) == 0 {
		log.Infof("No deployments or statefulsets found to scale down")
		return scaledApps, nil
	}

	log.Successf("Scaled down %d deployment(s):", len(scaledDeployments))
	for _, dep := range scaledDeployments {
		log.Infof("  - %s (replicas: %d -> 0)", dep.Name, dep.Replicas)
	}

	log.Successf("Scaled down %d statefulsets(s):", len(scaledStatefulSets))
	for _, dep := range scaledStatefulSets {
		log.Infof("  - %s (replicas: %d -> 0)", dep.Name, dep.Replicas)
	}

	var podSelectors []string
	for _, app := range scaledApps {
		if app.PodSelector != "" {
			podSelectors = append(podSelectors, app.PodSelector)
		}
	}
	slices.Sort(podSelectors)
	podSelectors = slices.Compact(podSelectors)

	if err := waitForPodsToTerminate(ctx, k8sClient, namespace, podSelectors, terminationTimeout, log); err != nil {
		return scaledApps, fmt.Errorf("failed waiting for pods to terminate: %w", err)
	}

	return scaledApps, nil
}

// ScaleDownWithLockParams contains parameters for ScaleDownWithLock
//
//nolint:revive // Keeping full name for clarity as this is a parameter struct for ScaleDownWithLock
type ScaleDownWithLockParams struct {
	K8sClient     *k8s.Client
	Namespace     string
	LabelSelector string
	Datastore     string
	AllSelectors  restorelock.LabelSelectors
	Log           *logger.Logger
}

// ScaleDownWithLock scales down deployments and statefulsets with restore lock protection.
// It first checks for conflicting restore operations, acquires a lock, then scales down.
// Returns the list of scaled resources that can be used for scale-up later.
//
//nolint:revive // Package name "scale" with function "ScaleDownWithLock" is intentionally verbose for clarity
func ScaleDownWithLock(params ScaleDownWithLockParams) ([]k8s.AppsScale, error) {
	// Check for conflicting restore operations
	if err := restorelock.CheckForConflicts(
		params.K8sClient,
		params.Namespace,
		params.Datastore,
		params.AllSelectors,
		params.Log,
	); err != nil {
		return nil, err
	}

	// Acquire restore lock before scaling down
	if err := restorelock.AcquireLock(
		params.K8sClient,
		params.Namespace,
		params.LabelSelector,
		params.Datastore,
		params.Log,
	); err != nil {
		return nil, err
	}

	// Scale down (the lock will be released when scaling up or on cleanup)
	scaledApps, err := ScaleDown(params.K8sClient, params.Namespace, params.LabelSelector, params.Log)
	if err != nil {
		// Release lock on scale-down failure
		releaseLockErr := restorelock.ReleaseLock(params.K8sClient, params.Namespace, params.LabelSelector, params.Log)
		if releaseLockErr != nil {
			params.Log.Errorf("Failed to release lock for scale down deployments: %s", releaseLockErr.Error())
			params.Log.Warningf("To manually remove a restore lock, run:\n"+
				"  kubectl annotate deployment,statefulset -l %s %s- %s- -n %s",
				params.LabelSelector,
				k8s.RestoreInProgressAnnotation,
				k8s.RestoreStartedAtAnnotation,
				params.Namespace,
			)
		}
		return nil, err
	}

	return scaledApps, nil
}

// ScaleUpAndReleaseLock scales up resources from annotations and releases the restore lock
//
//nolint:revive // Package name "scale" with function "ScaleUpAndReleaseLock" is intentionally verbose for clarity
func ScaleUpAndReleaseLock(k8sClient *k8s.Client, namespace, labelSelector string, log *logger.Logger) error {
	// Scale up first
	if err := ScaleUpFromAnnotations(k8sClient, namespace, labelSelector, log); err != nil {
		return err
	}

	// Release restore lock
	if err := restorelock.ReleaseLock(k8sClient, namespace, labelSelector, log); err != nil {
		log.Warningf("Failed to release restore lock: %v", err)
		// Don't return error - scale up succeeded, lock release is secondary
	}

	return nil
}

// waitForPodsToTerminate polls until no pod matches any of the pod selectors
func waitForPodsToTerminate(ctx context.Context, k8sClient *k8s.Client, namespace string, podSelectors []string, terminationTimeout time.Duration, log *logger.Logger) error {
	ticker := time.NewTicker(podTerminationCheckInterval)
	defer ticker.Stop()

	timeout := time.After(terminationTimeout)

	log.Infof("Waiting for pods to terminate...")

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for pods to terminate: %w", ctx.Err())
		case <-timeout:
			return fmt.Errorf("timeout waiting for pods to terminate after %v", terminationTimeout)
		case <-ticker.C:
			total := 0
			for _, selector := range podSelectors {
				podList, err := k8sClient.Clientset().CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: selector,
				})
				if err != nil {
					return fmt.Errorf("failed to list pods: %w", err)
				}
				for _, pod := range podList.Items {
					// Finished pods (e.g. evicted) linger after scale-to-0 and never go away on their own.
					if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
						total++
					}
				}
			}

			if total == 0 {
				log.Successf("All pods have terminated")
				return nil
			}

			log.Infof("Waiting for %d pod(s) to terminate...", total)
		}
	}
}

// ScaleUpFromAnnotations scales up deployments and statefulsets that have pre-restore-replicas annotations.
// It attempts every annotated workload and reports all that could not be scaled up.
//
//nolint:revive // Package name "scale" with function "ScaleUpFromAnnotations" is intentionally verbose for clarity
func ScaleUpFromAnnotations(k8sClient *k8s.Client, namespace, labelSelector string, log *logger.Logger) error {
	log.Infof("Scaling up deployments from annotations (selector: %s)...", labelSelector)

	scaledDeployments, depErr := k8sClient.ScaleUpDeploymentsFromAnnotations(namespace, labelSelector)
	if depErr != nil {
		depErr = fmt.Errorf("failed to scale up deployments from annotations: %w", depErr)
	}

	scaledStatefulSets, stsErr := k8sClient.ScaleUpStatefulSetsFromAnnotations(namespace, labelSelector)
	if stsErr != nil {
		stsErr = fmt.Errorf("failed to scale up statefulsets from annotations: %w", stsErr)
	}

	if len(scaledDeployments) == 0 && len(scaledStatefulSets) == 0 {
		if depErr == nil && stsErr == nil {
			log.Infof("No statefulsets found with pre-restore annotations to scale up")
		}
		return errors.Join(depErr, stsErr)
	}

	log.Successf("Scaled up %d deployment(s) successfully:", len(scaledDeployments))
	for _, dep := range scaledDeployments {
		log.Infof("  - %s (replicas: 0 -> %d)", dep.Name, dep.Replicas)
	}

	log.Successf("Scaled up %d statefulset(s) successfully:", len(scaledStatefulSets))
	for _, dep := range scaledStatefulSets {
		log.Infof("  - %s (replicas: 0 -> %d)", dep.Name, dep.Replicas)
	}

	return errors.Join(depErr, stsErr)
}

// WaitForReady polls until every deployment and statefulset matching the label selector
// reports all desired replicas ready, or ctx is done.
//
//nolint:revive // Package name "scale" with function "WaitForReady" is intentionally verbose for clarity
func WaitForReady(ctx context.Context, k8sClient *k8s.Client, namespace, labelSelector string, log *logger.Logger) error {
	ticker := time.NewTicker(readinessCheckInterval)
	defer ticker.Stop()

	log.Infof("Waiting for workloads to become ready (selector: %s)...", labelSelector)

	for {
		notReady, err := notReadyWorkloads(ctx, k8sClient, namespace, labelSelector)
		if err != nil {
			return err
		}
		if len(notReady) == 0 {
			log.Successf("All workloads are ready")
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for workloads to become ready: %v: %w", notReady, ctx.Err())
		case <-ticker.C:
			log.Infof("Waiting for %d workload(s) to become ready: %v", len(notReady), notReady)
		}
	}
}

func notReadyWorkloads(ctx context.Context, k8sClient *k8s.Client, namespace, labelSelector string) ([]string, error) {
	opts := metav1.ListOptions{LabelSelector: labelSelector}
	var notReady []string

	deployments, err := k8sClient.Clientset().AppsV1().Deployments(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to list deployments: %w", err)
	}
	for _, dep := range deployments.Items {
		if dep.Spec.Replicas != nil && dep.Status.ReadyReplicas < *dep.Spec.Replicas {
			notReady = append(notReady, "deployment/"+dep.Name)
		}
	}

	statefulSets, err := k8sClient.Clientset().AppsV1().StatefulSets(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to list statefulsets: %w", err)
	}
	for _, sts := range statefulSets.Items {
		if sts.Spec.Replicas != nil && sts.Status.ReadyReplicas < *sts.Spec.Replicas {
			notReady = append(notReady, "statefulset/"+sts.Name)
		}
	}

	return notReady, nil
}
