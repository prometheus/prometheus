// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kubernetes

import (
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// trimInformerObject runs before indexing and event delivery. Keep metadata
// used by discovery and client-go, including resource versions, labels,
// annotations, and owner references. The transform must be idempotent.
func trimInformerObject(obj any) (any, error) {
	if meta, ok := obj.(metav1.Object); ok {
		meta.SetManagedFields(nil)
	}

	switch obj := obj.(type) {
	case *apiv1.Pod:
		// All three pod consumers (pod, endpoints, and endpointslice) only
		// need the node name and container names, images, and ports.
		obj.Spec = apiv1.PodSpec{
			NodeName:       obj.Spec.NodeName,
			Containers:     trimContainers(obj.Spec.Containers),
			InitContainers: trimContainers(obj.Spec.InitContainers),
		}
		status := apiv1.PodStatus{
			Phase:                 obj.Status.Phase,
			PodIP:                 obj.Status.PodIP,
			HostIP:                obj.Status.HostIP,
			ContainerStatuses:     trimContainerStatuses(obj.Status.ContainerStatuses),
			InitContainerStatuses: trimContainerStatuses(obj.Status.InitContainerStatuses),
		}
		for _, condition := range obj.Status.Conditions {
			if condition.Type == apiv1.PodReady {
				status.Conditions = []apiv1.PodCondition{{Type: condition.Type, Status: condition.Status}}
				break
			}
		}
		obj.Status = status
	case *appsv1.ReplicaSet:
		// Only used to look up a pod's owning Deployment.
		obj.Spec = appsv1.ReplicaSetSpec{}
		obj.Status = appsv1.ReplicaSetStatus{}
	case *batchv1.Job:
		// Only used to look up a pod's owning CronJob.
		obj.Spec = batchv1.JobSpec{}
		obj.Status = batchv1.JobStatus{}
	}
	return obj, nil
}

func trimContainers(containers []apiv1.Container) []apiv1.Container {
	for i, c := range containers {
		containers[i] = apiv1.Container{Name: c.Name, Image: c.Image, Ports: c.Ports}
	}
	// Target builders append init containers to this slice. Prevent append
	// from writing into the cached object's backing array.
	return slices.Clip(containers)
}

func trimContainerStatuses(statuses []apiv1.ContainerStatus) []apiv1.ContainerStatus {
	for i, s := range statuses {
		statuses[i] = apiv1.ContainerStatus{Name: s.Name, ContainerID: s.ContainerID}
	}
	return statuses
}
