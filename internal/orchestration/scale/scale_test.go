package scale

import (
	"context"
	"testing"
	"time"

	"github.com/stackvista/stackstate-backup-cli/internal/clients/k8s"
	"github.com/stackvista/stackstate-backup-cli/internal/foundation/config"
	"github.com/stackvista/stackstate-backup-cli/internal/foundation/logger"
	"github.com/stackvista/stackstate-backup-cli/internal/orchestration/restorelock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// TestScaleDown_Success tests successful scale down with immediate pod termination
func TestScaleDown_Success(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false) // quiet mode for tests

	// Create test deployments
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 3)
	deploy2 := createDeployment("deploy2", map[string]string{"app": "test"}, 5)

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Create pods that match the label selector
	pod1 := createPod("pod1", map[string]string{"app": "test"}, corev1.PodRunning)
	pod2 := createPod("pod2", map[string]string{"app": "test"}, corev1.PodRunning)

	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Delete pods immediately (simulating fast termination)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = fakeClient.CoreV1().Pods("test-ns").Delete(
			context.Background(), "pod1", metav1.DeleteOptions{},
		)
		_ = fakeClient.CoreV1().Pods("test-ns").Delete(
			context.Background(), "pod2", metav1.DeleteOptions{},
		)
	}()

	// Execute scale down
	scaledDeployments, err := ScaleDown(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)
	assert.Len(t, scaledDeployments, 2)
	assert.Equal(t, "deploy1", scaledDeployments[0].Name)
	assert.Equal(t, int32(3), scaledDeployments[0].Replicas)
	assert.Equal(t, "deploy2", scaledDeployments[1].Name)
	assert.Equal(t, int32(5), scaledDeployments[1].Replicas)

	// Verify deployments were scaled to 0
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)
}

// TestScaleDown_NoDeployments tests scale down when no deployments match the selector
func TestScaleDown_NoDeployments(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment with different labels
	deploy := createDeployment("other-deploy", map[string]string{"app": "other"}, 2)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Execute scale down with non-matching selector
	scaledDeployments, err := ScaleDown(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)
	assert.Empty(t, scaledDeployments)

	// Verify the other deployment was not scaled
	deployAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "other-deploy", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(2), *deployAfter.Spec.Replicas)
}

// TestScaleDown_PodsInTerminalState tests that pods in terminal states are ignored
func TestScaleDown_PodsInTerminalState(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment
	deploy := createDeployment("deploy1", map[string]string{"app": "test"}, 3)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Create pods in terminal states (ignored by waitForPodsToTerminate)
	pod1 := createPod("pod1", map[string]string{"app": "test"}, corev1.PodSucceeded)
	pod2 := createPod("pod2", map[string]string{"app": "test"}, corev1.PodFailed)

	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Execute scale down
	scaledDeployments, err := ScaleDown(client, "test-ns", "app=test", log)

	// Finished pods are never deleted here: the wait must not count them
	require.NoError(t, err)
	assert.Len(t, scaledDeployments, 1)
}

// TestScaleDown_PodsBeingDeleted tests that pods with DeletionTimestamp are handled correctly
func TestScaleDown_PodsBeingDeleted(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment
	deploy := createDeployment("deploy1", map[string]string{"app": "test"}, 2)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Create pod with DeletionTimestamp set (being deleted)
	now := metav1.Now()
	pod := createPod("pod1", map[string]string{"app": "test"}, corev1.PodRunning)
	pod.DeletionTimestamp = &now

	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Delete pod after a short delay
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = fakeClient.CoreV1().Pods("test-ns").Delete(
			context.Background(), "pod1", metav1.DeleteOptions{},
		)
	}()

	// Execute scale down
	scaledDeployments, err := ScaleDown(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)
	assert.Len(t, scaledDeployments, 1)
}

// TestScaleDown_K8sError tests error handling when K8s API fails
func TestScaleDown_K8sError(t *testing.T) {
	// Note: This test demonstrates the pattern, but fake clientset doesn't easily simulate errors
	// In a real scenario with mocks, we would inject errors
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Attempt to scale in non-existent namespace (will return empty list, not error with fake client)
	scaledDeployments, err := ScaleDown(client, "nonexistent-ns", "app=test", log)

	// With fake client, this succeeds with empty results
	require.NoError(t, err)
	assert.Empty(t, scaledDeployments)
}

// TestScaleDown_IntegrationWithScaleUpFromAnnotations tests the full cycle
func TestScaleDown_IntegrationWithScaleUpFromAnnotations(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployments
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 3)
	deploy2 := createDeployment("deploy2", map[string]string{"app": "test"}, 5)

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Create pods (will be removed to simulate termination)
	pod1 := createPod("pod1", map[string]string{"app": "test"}, corev1.PodRunning)
	_, err = fakeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), &pod1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Delete pod after delay
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = fakeClient.CoreV1().Pods("test-ns").Delete(
			context.Background(), "pod1", metav1.DeleteOptions{},
		)
	}()

	// Scale down
	scaledDeployments, err := ScaleDown(client, "test-ns", "app=test", log)
	require.NoError(t, err)
	assert.Len(t, scaledDeployments, 2)

	// Verify scaled to 0
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)

	// Verify annotations were added
	assert.Equal(t, "3", deploy1After.Annotations[k8s.PreRestoreReplicasAnnotation])
	deploy2After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy2", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "5", deploy2After.Annotations[k8s.PreRestoreReplicasAnnotation])

	// Scale back up using annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)
	require.NoError(t, err)

	// Verify scaled back to original values
	deploy1Final, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deploy1Final.Spec.Replicas)

	// Verify annotation was removed
	_, exists := deploy1Final.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)

	deploy2Final, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy2", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(5), *deploy2Final.Spec.Replicas)

	// Verify annotation was removed
	_, exists = deploy2Final.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)
}

// TestScaleUpFromAnnotations_Success tests successful scale up from annotations
func TestScaleUpFromAnnotations_Success(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployments at scale 0 with annotations
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 0)
	deploy1.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "3",
	}
	deploy2 := createDeployment("deploy2", map[string]string{"app": "test"}, 0)
	deploy2.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "5",
	}

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)

	// Verify deployments were scaled up
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deploy1After.Spec.Replicas)

	// Verify annotation was removed
	_, exists := deploy1After.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)

	deploy2After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy2", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(5), *deploy2After.Spec.Replicas)

	// Verify annotation was removed
	_, exists = deploy2After.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)
}

// TestScaleUpFromAnnotations_NoAnnotations tests scale up when deployments have no annotations
func TestScaleUpFromAnnotations_NoAnnotations(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployments without annotations
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 0)
	deploy2 := createDeployment("deploy2", map[string]string{"app": "test"}, 2)

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Assertions - should succeed (no-op)
	require.NoError(t, err)

	// Verify deployments remain unchanged
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)

	deploy2After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy2", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(2), *deploy2After.Spec.Replicas)
}

// TestScaleUpFromAnnotations_MixedDeployments tests scale up with some annotated and some not
func TestScaleUpFromAnnotations_MixedDeployments(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment with annotation
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 0)
	deploy1.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "3",
	}

	// Create deployment without annotation
	deploy2 := createDeployment("deploy2", map[string]string{"app": "test"}, 0)

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	_, err = fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy2, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)

	// Verify only annotated deployment was scaled up
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deploy1After.Spec.Replicas)

	// Verify annotation was removed from deploy1
	_, exists := deploy1After.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)

	// Verify deploy2 remains unchanged
	deploy2After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy2", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy2After.Spec.Replicas)
}

// TestScaleUpFromAnnotations_InvalidAnnotationValue tests error handling for invalid annotation
func TestScaleUpFromAnnotations_InvalidAnnotationValue(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment with invalid annotation value
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 0)
	deploy1.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "invalid",
	}

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Should return error
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse replicas annotation")

	// Verify deployment was not scaled
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)
}

// TestScaleUpFromAnnotations_EmptySelector tests scale up with selector matching no deployments
func TestScaleUpFromAnnotations_EmptySelector(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment with different labels
	deploy1 := createDeployment("deploy1", map[string]string{"app": "other"}, 0)
	deploy1.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "3",
	}

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations with non-matching selector
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Should succeed (no-op)
	require.NoError(t, err)

	// Verify deployment was not scaled
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)

	// Verify annotation still exists
	assert.Equal(t, "3", deploy1After.Annotations[k8s.PreRestoreReplicasAnnotation])
}

// TestScaleUpFromAnnotations_ZeroReplicas tests scale up with annotation value "0"
func TestScaleUpFromAnnotations_ZeroReplicas(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create deployment with annotation value "0"
	deploy1 := createDeployment("deploy1", map[string]string{"app": "test"}, 0)
	deploy1.Annotations = map[string]string{
		k8s.PreRestoreReplicasAnnotation: "0",
	}

	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy1, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	// Scale up from annotations
	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", log)

	// Should succeed
	require.NoError(t, err)

	// Verify deployment remains at 0 replicas
	deploy1After, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "deploy1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deploy1After.Spec.Replicas)

	// Verify annotation was removed
	_, exists := deploy1After.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)
}

// TestScaleUpFromAnnotations_ContinuesPastFailure tests that one failing workload does not leave the others down
func TestScaleUpFromAnnotations_ContinuesPastFailure(t *testing.T) {
	ctx := context.Background()
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	labels := map[string]string{"app": "test"}

	broken := createDeployment("broken", labels, 0)
	broken.Annotations = map[string]string{k8s.PreRestoreReplicasAnnotation: "invalid"}
	healthy := createDeployment("healthy", labels, 0)
	healthy.Annotations = map[string]string{k8s.PreRestoreReplicasAnnotation: "2"}
	sts := createStatefulSet("sts1", labels, 0)
	sts.Annotations = map[string]string{k8s.PreRestoreReplicasAnnotation: "3"}
	for _, d := range []*appsv1.Deployment{&broken, &healthy} {
		_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, d, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	_, err := fakeClient.AppsV1().StatefulSets("test-ns").Create(ctx, &sts, metav1.CreateOptions{})
	require.NoError(t, err)

	err = ScaleUpFromAnnotations(client, "test-ns", "app=test", logger.New(true, false))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "deployment broken")
	healthyAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(ctx, "healthy", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(2), *healthyAfter.Spec.Replicas)
	stsAfter, err := fakeClient.AppsV1().StatefulSets("test-ns").Get(ctx, "sts1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(3), *stsAfter.Spec.Replicas)
}

// Helper function to create a deployment for testing
func createDeployment(name string, labels map[string]string, replicas int32) appsv1.Deployment {
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test-ns",
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "test:latest",
						},
					},
				},
			},
		},
	}
}

// Helper function to create a pod for testing
func createPod(name string, labels map[string]string, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test-ns",
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "test-container",
					Image: "test:latest",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

// Helper function to create a statefulset for testing
func createStatefulSet(name string, labels map[string]string, replicas int32) appsv1.StatefulSet {
	return appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test-ns",
			Labels:    labels,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "test:latest",
						},
					},
				},
			},
		},
	}
}

// TestScaleDownWithLock_Success tests successful lock acquisition and scale down
func TestScaleDownWithLock_Success(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create test deployment
	deploy := createDeployment("api-server", map[string]string{"app": "test"}, 3)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	allSelectors := restorelock.LabelSelectors{
		config.DatastoreElasticsearch: "app=test",
	}

	// Execute scale down with lock
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=test",
		Datastore:     config.DatastoreElasticsearch,
		AllSelectors:  allSelectors,
		Log:           log,
	})

	// Assertions
	require.NoError(t, err)
	require.Len(t, scaledApps, 1)
	assert.Equal(t, "api-server", scaledApps[0].Name)
	assert.Equal(t, int32(3), scaledApps[0].Replicas)

	// Verify deployment was scaled to 0
	deployAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "api-server", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deployAfter.Spec.Replicas)

	// Verify lock was acquired on deployment
	assert.Equal(t, config.DatastoreElasticsearch, deployAfter.Annotations[k8s.RestoreInProgressAnnotation])
	assert.NotEmpty(t, deployAfter.Annotations[k8s.RestoreStartedAtAnnotation])
}

// TestScaleDownWithLock_ConflictSameDatastore tests conflict detection for same datastore
func TestScaleDownWithLock_ConflictSameDatastore(t *testing.T) {
	// Create deployment with existing lock
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "test",
			},
			Annotations: map[string]string{
				k8s.RestoreInProgressAnnotation: config.DatastoreElasticsearch,
				k8s.RestoreStartedAtAnnotation:  "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
		},
	}

	fakeClient := fake.NewSimpleClientset(deploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	allSelectors := restorelock.LabelSelectors{
		config.DatastoreElasticsearch: "app=test",
	}

	// Execute scale down with lock - should fail due to existing lock
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=test",
		Datastore:     config.DatastoreElasticsearch,
		AllSelectors:  allSelectors,
		Log:           log,
	})

	// Assertions
	require.Error(t, err)
	assert.Nil(t, scaledApps)
	assert.Contains(t, err.Error(), "cannot start elasticsearch restore")
	assert.Contains(t, err.Error(), "another elasticsearch restore is already in progress")
}

// TestScaleDownWithLock_MutualExclusionConflict tests mutual exclusion between stackgraph and settings
func TestScaleDownWithLock_MutualExclusionConflict(t *testing.T) {
	// Create stackgraph deployment with existing lock
	stackgraphDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stackgraph-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "stackgraph",
			},
			Annotations: map[string]string{
				k8s.RestoreInProgressAnnotation: config.DatastoreStackgraph,
				k8s.RestoreStartedAtAnnotation:  "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
		},
	}

	// Settings deployment without lock
	settingsDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "settings-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "settings",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
		},
	}

	fakeClient := fake.NewSimpleClientset(stackgraphDeploy, settingsDeploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	allSelectors := restorelock.LabelSelectors{
		config.DatastoreStackgraph: "app=stackgraph",
		config.DatastoreSettings:   "app=settings",
	}

	// Try to start settings restore when stackgraph is running
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=settings",
		Datastore:     config.DatastoreSettings,
		AllSelectors:  allSelectors,
		Log:           log,
	})

	// Assertions
	require.Error(t, err)
	assert.Nil(t, scaledApps)
	assert.Contains(t, err.Error(), "cannot start settings restore")
	assert.Contains(t, err.Error(), "stackgraph restore is in progress")
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// TestScaleDownWithLock_NoConflictIndependentDatastores tests that independent datastores don't block each other
func TestScaleDownWithLock_NoConflictIndependentDatastores(t *testing.T) {
	// Create elasticsearch deployment with existing lock
	esDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "es-master",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "elasticsearch",
			},
			Annotations: map[string]string{
				k8s.RestoreInProgressAnnotation: config.DatastoreElasticsearch,
				k8s.RestoreStartedAtAnnotation:  "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
		},
	}

	// Clickhouse deployment without lock
	chDeploy := createDeployment("clickhouse", map[string]string{"app": "clickhouse"}, 2)

	fakeClient := fake.NewSimpleClientset(esDeploy, &chDeploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	allSelectors := restorelock.LabelSelectors{
		config.DatastoreElasticsearch: "app=elasticsearch",
		config.DatastoreClickhouse:    "app=clickhouse",
	}

	// Clickhouse restore should succeed even though elasticsearch is running
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=clickhouse",
		Datastore:     config.DatastoreClickhouse,
		AllSelectors:  allSelectors,
		Log:           log,
	})

	// Assertions
	require.NoError(t, err)
	assert.Len(t, scaledApps, 1)
	assert.Equal(t, "clickhouse", scaledApps[0].Name)
}

// TestScaleDownWithLock_WithStatefulSet tests lock acquisition with statefulsets
func TestScaleDownWithLock_WithStatefulSet(t *testing.T) {
	// Setup fake client and create statefulset
	sts := createStatefulSet("victoria-metrics", map[string]string{"app": "vm"}, 2)
	fakeClient := fake.NewSimpleClientset(&sts)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	allSelectors := restorelock.LabelSelectors{config.DatastoreVictoriaMetrics: "app=vm"}

	// Execute scale down with lock and verify success
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=vm",
		Datastore:     config.DatastoreVictoriaMetrics,
		AllSelectors:  allSelectors,
		Log:           log,
	})
	require.NoError(t, err)
	require.Len(t, scaledApps, 1)
	assert.Equal(t, "victoria-metrics", scaledApps[0].Name)

	// Verify statefulset state after scale down
	stsAfter, err := fakeClient.AppsV1().StatefulSets("test-ns").Get(
		context.Background(), "victoria-metrics", metav1.GetOptions{},
	)
	require.NoError(t, err)

	// StatefulSet-specific assertions
	assert.Equal(t, int32(0), *stsAfter.Spec.Replicas, "StatefulSet should be scaled to 0")
	assert.Equal(t, config.DatastoreVictoriaMetrics, stsAfter.Annotations[k8s.RestoreInProgressAnnotation])
	assert.Equal(t, "2", stsAfter.Annotations[k8s.PreRestoreReplicasAnnotation], "Original replica count should be saved")
}

// TestScaleUpAndReleaseLock_Success tests successful scale up and lock release
func TestScaleUpAndReleaseLock_Success(t *testing.T) {
	// Create deployment at scale 0 with annotations (lock and replicas)
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "test",
			},
			Annotations: map[string]string{
				k8s.PreRestoreReplicasAnnotation: "3",
				k8s.RestoreInProgressAnnotation:  config.DatastoreElasticsearch,
				k8s.RestoreStartedAtAnnotation:   "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32), // 0 replicas
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "test:latest"},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(deploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Verify lock exists before scale up
	locks, err := client.GetRestoreLocks("test-ns", "app=test")
	require.NoError(t, err)
	require.Len(t, locks, 1)

	// Execute scale up and release lock
	err = ScaleUpAndReleaseLock(client, "test-ns", "app=test", log)

	// Assertions
	require.NoError(t, err)

	// Verify deployment was scaled up
	deployAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "api-server", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deployAfter.Spec.Replicas)

	// Verify pre-restore annotation was removed
	_, exists := deployAfter.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, exists)

	// Verify lock was released
	locks, err = client.GetRestoreLocks("test-ns", "app=test")
	require.NoError(t, err)
	assert.Empty(t, locks)
}

// TestScaleUpAndReleaseLock_WithStatefulSet tests scale up and lock release with statefulset
func TestScaleUpAndReleaseLock_WithStatefulSet(t *testing.T) {
	// Create statefulset at scale 0 with annotations
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "victoria-metrics",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "vm",
			},
			Annotations: map[string]string{
				k8s.PreRestoreReplicasAnnotation: "2",
				k8s.RestoreInProgressAnnotation:  config.DatastoreVictoriaMetrics,
				k8s.RestoreStartedAtAnnotation:   "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(int32), // 0 replicas
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "vm"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "vm"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "test:latest"},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(sts)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Execute scale up and release lock
	err := ScaleUpAndReleaseLock(client, "test-ns", "app=vm", log)

	// Assertions
	require.NoError(t, err)

	// Verify statefulset was scaled up
	stsAfter, err := fakeClient.AppsV1().StatefulSets("test-ns").Get(
		context.Background(), "victoria-metrics", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(2), *stsAfter.Spec.Replicas)

	// Verify lock was released
	locks, err := client.GetRestoreLocks("test-ns", "app=vm")
	require.NoError(t, err)
	assert.Empty(t, locks)
}

// TestScaleUpAndReleaseLock_NoLockToRelease tests scale up when no lock exists
func TestScaleUpAndReleaseLock_NoLockToRelease(t *testing.T) {
	// Create deployment with pre-restore annotation but no lock
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "test",
			},
			Annotations: map[string]string{
				k8s.PreRestoreReplicasAnnotation: "3",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32), // 0 replicas
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "test:latest"},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(deploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Execute scale up and release lock - should succeed even with no lock
	err := ScaleUpAndReleaseLock(client, "test-ns", "app=test", log)

	// Assertions - should succeed (release lock is non-blocking)
	require.NoError(t, err)

	// Verify deployment was scaled up
	deployAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "api-server", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deployAfter.Spec.Replicas)
}

// TestScaleUpAndReleaseLock_ScaleUpError tests that error is returned when scale up fails
func TestScaleUpAndReleaseLock_ScaleUpError(t *testing.T) {
	// Create deployment with invalid annotation value
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-server",
			Namespace: "test-ns",
			Labels: map[string]string{
				"app": "test",
			},
			Annotations: map[string]string{
				k8s.PreRestoreReplicasAnnotation: "invalid",
				k8s.RestoreInProgressAnnotation:  config.DatastoreElasticsearch,
				k8s.RestoreStartedAtAnnotation:   "2025-01-01T12:00:00Z",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "test:latest"},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(deploy)
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Execute scale up - should fail due to invalid annotation
	err := ScaleUpAndReleaseLock(client, "test-ns", "app=test", log)

	// Assertions
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse replicas annotation")

	// Verify lock was NOT released (scale up failed before release)
	locks, err := client.GetRestoreLocks("test-ns", "app=test")
	require.NoError(t, err)
	assert.Len(t, locks, 1) // Lock should still exist
}

// TestScaleDownWithLock_FullCycle tests the complete lock/scale-down/restore/scale-up/unlock cycle
func TestScaleDownWithLock_FullCycle(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	log := logger.New(true, false)

	// Create test deployment
	deploy := createDeployment("api-server", map[string]string{"app": "test"}, 3)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(
		context.Background(), &deploy, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	allSelectors := restorelock.LabelSelectors{
		config.DatastoreElasticsearch: "app=test",
	}

	// Step 1: Scale down with lock
	scaledApps, err := ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=test",
		Datastore:     config.DatastoreElasticsearch,
		AllSelectors:  allSelectors,
		Log:           log,
	})
	require.NoError(t, err)
	assert.Len(t, scaledApps, 1)

	// Verify deployment is scaled down and locked
	deployMid, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "api-server", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), *deployMid.Spec.Replicas)
	assert.Equal(t, config.DatastoreElasticsearch, deployMid.Annotations[k8s.RestoreInProgressAnnotation])
	assert.Equal(t, "3", deployMid.Annotations[k8s.PreRestoreReplicasAnnotation])

	// Verify a second restore attempt would be blocked
	_, err = ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=test",
		Datastore:     config.DatastoreElasticsearch,
		AllSelectors:  allSelectors,
		Log:           log,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another elasticsearch restore is already in progress")

	// Step 2: Scale up and release lock
	err = ScaleUpAndReleaseLock(client, "test-ns", "app=test", log)
	require.NoError(t, err)

	// Verify deployment is scaled back up and lock is released
	deployFinal, err := fakeClient.AppsV1().Deployments("test-ns").Get(
		context.Background(), "api-server", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deployFinal.Spec.Replicas)
	_, hasLock := deployFinal.Annotations[k8s.RestoreInProgressAnnotation]
	assert.False(t, hasLock)
	_, hasReplicas := deployFinal.Annotations[k8s.PreRestoreReplicasAnnotation]
	assert.False(t, hasReplicas)

	// Verify a new restore can now be started
	scaledApps, err = ScaleDownWithLock(ScaleDownWithLockParams{
		K8sClient:     client,
		Namespace:     "test-ns",
		LabelSelector: "app=test",
		Datastore:     config.DatastoreElasticsearch,
		AllSelectors:  allSelectors,
		Log:           log,
	})
	require.NoError(t, err)
	assert.Len(t, scaledApps, 1)
}

// The restore label sits on the workload only; pods must be found through spec.selector.
func TestScaleDown_WaitsForPodsSelectedByWorkload(t *testing.T) {
	podLabels := map[string]string{"app": "receiver"}
	deploy := createDeployment("receiver", podLabels, 1)
	deploy.Labels = map[string]string{"restore": "true"}
	sts := createStatefulSet("receiver-sts", podLabels, 1)
	sts.Labels = map[string]string{"restore": "true"}
	sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "receiver-sts"}}

	tests := []struct {
		name string
		kind string
		pod  string
	}{
		{"deployment", "deployment", "receiver-0"},
		{"statefulset", "statefulset", "receiver-sts-0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset()
			client := k8s.NewTestClient(fakeClient)
			ctx := context.Background()
			podAppLabel := "receiver"
			if tt.kind == "deployment" {
				_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
				require.NoError(t, err)
			} else {
				podAppLabel = "receiver-sts"
				_, err := fakeClient.AppsV1().StatefulSets("test-ns").Create(ctx, &sts, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			pod := createPod(tt.pod, map[string]string{"app": podAppLabel}, corev1.PodRunning)
			_, err := fakeClient.CoreV1().Pods("test-ns").Create(ctx, &pod, metav1.CreateOptions{})
			require.NoError(t, err)

			go func() {
				time.Sleep(3 * time.Second)
				_ = fakeClient.CoreV1().Pods("test-ns").Delete(ctx, tt.pod, metav1.DeleteOptions{})
			}()

			_, err = ScaleDown(client, "test-ns", "restore=true", logger.New(true, false))
			require.NoError(t, err)

			_, err = fakeClient.CoreV1().Pods("test-ns").Get(ctx, tt.pod, metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(err), "ScaleDown returned while the pod still existed")
		})
	}
}

func TestScaleDown_IgnoresFinishedPodsButWaitsForRunningOnes(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	ctx := context.Background()
	labels := map[string]string{"app": "test"}

	deploy := createDeployment("deploy1", labels, 1)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
	require.NoError(t, err)
	for _, pod := range []corev1.Pod{
		createPod("evicted", labels, corev1.PodFailed),
		createPod("done", labels, corev1.PodSucceeded),
		createPod("running", labels, corev1.PodRunning),
	} {
		_, err = fakeClient.CoreV1().Pods("test-ns").Create(ctx, &pod, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	go func() {
		time.Sleep(3 * time.Second)
		_ = fakeClient.CoreV1().Pods("test-ns").Delete(ctx, "running", metav1.DeleteOptions{})
	}()

	_, err = ScaleDown(client, "test-ns", "app=test", logger.New(true, false))
	require.NoError(t, err)

	_, err = fakeClient.CoreV1().Pods("test-ns").Get(ctx, "running", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "ScaleDown returned while the running pod still existed")
	_, err = fakeClient.CoreV1().Pods("test-ns").Get(ctx, "evicted", metav1.GetOptions{})
	assert.NoError(t, err)
}

// A retry after a failed scale-down finds the workload already at 0 and must keep the recorded count.
func TestScaleDown_RetryKeepsRecordedReplicas(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	ctx := context.Background()
	labels := map[string]string{"app": "test"}

	deploy := createDeployment("deploy1", labels, 3)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
	require.NoError(t, err)
	sts := createStatefulSet("sts1", labels, 2)
	_, err = fakeClient.AppsV1().StatefulSets("test-ns").Create(ctx, &sts, metav1.CreateOptions{})
	require.NoError(t, err)

	for range 2 {
		scaled, err := ScaleDown(client, "test-ns", "app=test", logger.New(true, false))
		require.NoError(t, err)
		require.Len(t, scaled, 2)
		assert.Equal(t, int32(3), scaled[0].Replicas)
		assert.Equal(t, int32(2), scaled[1].Replicas)
	}

	deployAfter, err := fakeClient.AppsV1().Deployments("test-ns").Get(ctx, "deploy1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "3", deployAfter.Annotations[k8s.PreRestoreReplicasAnnotation])
	stsAfter, err := fakeClient.AppsV1().StatefulSets("test-ns").Get(ctx, "sts1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "2", stsAfter.Annotations[k8s.PreRestoreReplicasAnnotation])

	_, err = client.ScaleUpDeploymentsFromAnnotations("test-ns", "app=test")
	require.NoError(t, err)
	_, err = client.ScaleUpStatefulSetsFromAnnotations("test-ns", "app=test")
	require.NoError(t, err)

	deployUp, err := fakeClient.AppsV1().Deployments("test-ns").Get(ctx, "deploy1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(3), *deployUp.Spec.Replicas)
	stsUp, err := fakeClient.AppsV1().StatefulSets("test-ns").Get(ctx, "sts1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(2), *stsUp.Spec.Replicas)
}

func useFastPolling(t *testing.T) {
	t.Helper()
	origTermination, origReadiness := podTerminationCheckInterval, readinessCheckInterval
	podTerminationCheckInterval, readinessCheckInterval = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		podTerminationCheckInterval, readinessCheckInterval = origTermination, origReadiness
	})
}

func TestWaitForReady(t *testing.T) {
	useFastPolling(t)
	labels := map[string]string{"app.kubernetes.io/name": "hbase"}
	tests := []struct {
		name        string
		readyLater  bool
		expectError bool
	}{
		{name: "becomes ready", readyLater: true, expectError: false},
		{name: "times out", readyLater: false, expectError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset()
			client := k8s.NewTestClient(fakeClient)
			ctx := context.Background()

			deploy := createDeployment("hbase-console", labels, 1)
			deploy.Status.ReadyReplicas = 1
			_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
			require.NoError(t, err)
			sts := createStatefulSet("hbase-rs", labels, 3)
			_, err = fakeClient.AppsV1().StatefulSets("test-ns").Create(ctx, &sts, metav1.CreateOptions{})
			require.NoError(t, err)

			if tt.readyLater {
				go func() {
					time.Sleep(100 * time.Millisecond)
					current, getErr := fakeClient.AppsV1().StatefulSets("test-ns").Get(ctx, "hbase-rs", metav1.GetOptions{})
					if getErr != nil {
						return
					}
					current.Status.ReadyReplicas = 3
					_, _ = fakeClient.AppsV1().StatefulSets("test-ns").UpdateStatus(ctx, current, metav1.UpdateOptions{})
				}()
			}

			waitCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			err = WaitForReady(waitCtx, client, "test-ns", "app.kubernetes.io/name=hbase", logger.New(true, false))
			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "statefulset/hbase-rs")
				assert.NotContains(t, err.Error(), "deployment/hbase-console")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWaitForReady_ScaledToZeroIsReady(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	labels := map[string]string{"app.kubernetes.io/name": "hbase"}

	deploy := createDeployment("hbase-console", labels, 0)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(context.Background(), &deploy, metav1.CreateOptions{})
	require.NoError(t, err)

	err = WaitForReady(context.Background(), client, "test-ns", "app.kubernetes.io/name=hbase", logger.New(true, false))
	require.NoError(t, err)
}

func TestScaleDownWithTimeout_TimesOut(t *testing.T) {
	useFastPolling(t)
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	ctx := context.Background()
	labels := map[string]string{"app": "test"}

	deploy := createDeployment("deploy1", labels, 1)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
	require.NoError(t, err)
	pod := createPod("stuck", labels, corev1.PodRunning)
	_, err = fakeClient.CoreV1().Pods("test-ns").Create(ctx, &pod, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = ScaleDownWithTimeout(context.Background(), client, "test-ns", "app=test", 200*time.Millisecond, logger.New(true, false))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 200ms")
}

func TestScaleDownWithTimeout_StopsWhenContextCancelled(t *testing.T) {
	useFastPolling(t)
	fakeClient := fake.NewSimpleClientset()
	client := k8s.NewTestClient(fakeClient)
	ctx := context.Background()
	labels := map[string]string{"app": "test"}

	deploy := createDeployment("deploy1", labels, 1)
	_, err := fakeClient.AppsV1().Deployments("test-ns").Create(ctx, &deploy, metav1.CreateOptions{})
	require.NoError(t, err)
	pod := createPod("stuck", labels, corev1.PodRunning)
	_, err = fakeClient.CoreV1().Pods("test-ns").Create(ctx, &pod, metav1.CreateOptions{})
	require.NoError(t, err)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = ScaleDownWithTimeout(cancelCtx, client, "test-ns", "app=test", time.Minute, logger.New(true, false))
	require.ErrorIs(t, err, context.Canceled)
}
