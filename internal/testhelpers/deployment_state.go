package testhelpers

import (
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	appsv1 "k8s.io/api/apps/v1"
)

// DefaultGroupState fills WorkerGroupDeployments of a hand-built state from its Deployments map,
// as k8s.NewDeploymentState would for Deployments without worker groups. Use it for fixtures
// whose Deployments carry no build ID label.
func DefaultGroupState(s *k8s.DeploymentState) *k8s.DeploymentState {
	s.WorkerGroupDeployments = make(map[string]map[string]*appsv1.Deployment, len(s.Deployments))
	for buildID, d := range s.Deployments {
		s.WorkerGroupDeployments[buildID] = map[string]*appsv1.Deployment{temporaliov1alpha1.DefaultWorkerGroupName: d}
	}
	return s
}
