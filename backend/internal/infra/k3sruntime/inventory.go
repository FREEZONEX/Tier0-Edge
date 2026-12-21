package k3sruntime

import (
	"context"
	"slices"
	"time"

	"backend/internal/fleetprotocol"
)

const (
	deployment  = "deployment"
	statefulSet = "statefulset"
)

type ownerReference struct {
	APIVersion, Kind, Name, UID string
	Controller                  bool
}

type objectMetadata struct {
	Name, Namespace, UID, ResourceVersion string
	Generation                            int64
	CreationTimestamp                     time.Time
	DeletionTimestamp                     *time.Time
	Labels, Annotations                   map[string]string
	OwnerReferences                       []ownerReference
}

type containerSpec struct {
	Name, Image string
}

type workloadObject struct {
	Metadata objectMetadata
	Spec     struct {
		Replicas *int
		Template struct {
			Metadata objectMetadata
			Spec     struct {
				Containers []containerSpec
			}
		}
	}
	Status struct {
		ObservedGeneration             int64
		ReadyReplicas, UpdatedReplicas int
	}
}

type podObject struct {
	Metadata objectMetadata
	Status   struct {
		Conditions []struct {
			Type, Status string
		}
		ContainerStatuses []containerStatus
	}
}

type containerStatus struct {
	Name, ImageID string
	Ready         bool
	RestartCount  int
	State         struct {
		Running    *struct{ StartedAt time.Time }
		Waiting    *struct{ Reason string }
		Terminated *struct {
			StartedAt, FinishedAt time.Time
			Reason                string
		}
	}
}

type workload struct {
	object workloadObject
	kind   string
	pods   []podObject
}

type serviceContainer struct {
	workload *workload
	pod      *podObject
	name     string
	detail   fleetprotocol.Detail
}

func (c *client) owned(meta objectMetadata) bool {
	return meta.Namespace == c.namespace && meta.UID != "" && objectName.MatchString(meta.Name) && c.ownedLabels(meta)
}

func (c *client) ownedLabels(meta objectMetadata) bool {
	return meta.Labels[managedLabel] == "tier0-k3s" &&
		meta.Labels[installationLabel] == c.installation && meta.Labels[hiddenLabel] != "true"
}

func (c *client) workloads(ctx context.Context) ([]*workload, error) {
	deployments, err := listOwned[workloadObject](ctx, c, c.appsPath("deployments"))
	if err != nil {
		return nil, err
	}
	statefulSets, err := listOwned[workloadObject](ctx, c, c.appsPath("statefulsets"))
	if err != nil {
		return nil, err
	}
	replicaSets, err := listOwned[struct{ Metadata objectMetadata }](ctx, c, c.appsPath("replicasets"))
	if err != nil {
		return nil, err
	}
	pods, err := listOwned[podObject](ctx, c, c.corePath("pods"))
	if err != nil {
		return nil, err
	}

	byUID := make(map[string]*workload, len(deployments)+len(statefulSets))
	for kind, objects := range map[string][]workloadObject{deployment: deployments, statefulSet: statefulSets} {
		for _, object := range objects {
			if c.owned(object.Metadata) && c.ownedLabels(object.Spec.Template.Metadata) && object.Metadata.DeletionTimestamp == nil {
				byUID[object.Metadata.UID] = &workload{object: object, kind: kind}
			}
		}
	}
	type replicaOwner struct {
		name     string
		workload *workload
	}
	byReplicaSet := make(map[string]replicaOwner, len(replicaSets))
	for _, replica := range replicaSets {
		meta := replica.Metadata
		if !c.owned(meta) {
			continue
		}
		owner := controller(meta)
		workload := byUID[owner.UID]
		if workload != nil && workload.kind == deployment && owner.Kind == "Deployment" && owner.Name == workload.object.Metadata.Name {
			byReplicaSet[meta.UID] = replicaOwner{name: meta.Name, workload: workload}
		}
	}
	for _, pod := range pods {
		if !c.owned(pod.Metadata) {
			continue
		}
		owner := controller(pod.Metadata)
		var target *workload
		switch owner.Kind {
		case "ReplicaSet":
			if replica := byReplicaSet[owner.UID]; owner.Name == replica.name {
				target = replica.workload
			}
		case "StatefulSet":
			if candidate := byUID[owner.UID]; candidate != nil && candidate.kind == statefulSet && owner.Name == candidate.object.Metadata.Name {
				target = candidate
			}
		}
		if target != nil {
			target.pods = append(target.pods, pod)
		}
	}
	result := make([]*workload, 0, len(byUID))
	for _, workload := range byUID {
		slices.SortFunc(workload.pods, func(a, b podObject) int {
			return b.Metadata.CreationTimestamp.Compare(a.Metadata.CreationTimestamp)
		})
		result = append(result, workload)
	}
	return result, nil
}

func controller(meta objectMetadata) ownerReference {
	for _, owner := range meta.OwnerReferences {
		if owner.Controller && owner.APIVersion == "apps/v1" {
			return owner
		}
	}
	return ownerReference{}
}

func (w *workload) restartable() bool {
	// Must match the Role's resourceNames. Protected control and data plane
	// workloads (including the Backend Pod's sidecars) never reach PATCH.
	name := w.object.Metadata.Name
	return w.kind == statefulSet && (name == "source-stream-nats" || name == "emqx")
}

func (w *workload) replicas() int {
	if w.object.Spec.Replicas != nil {
		return *w.object.Spec.Replicas
	}
	return 1
}

func (w *workload) containers() []serviceContainer {
	results := make([]serviceContainer, 0, len(w.object.Spec.Template.Spec.Containers))
	for _, spec := range w.object.Spec.Template.Spec.Containers {
		if !objectName.MatchString(spec.Name) {
			continue
		}
		id := w.kind + ":" + w.object.Metadata.Name + ":" + spec.Name
		detail := fleetprotocol.Detail{Summary: fleetprotocol.Summary{
			ContainerID: id, ServiceName: spec.Name, DisplayName: spec.Name,
			Image: spec.Image, State: "starting", HealthStatus: "starting", Restartable: w.restartable() && w.replicas() > 0,
			Ports: []fleetprotocol.PortBinding{}, Labels: map[string]string{},
		}}
		var selected *podObject
		var ready int
		for i := range w.pods {
			pod := &w.pods[i]
			if pod.Metadata.DeletionTimestamp != nil {
				continue
			}
			if selected == nil {
				selected = pod
			}
			if status := pod.container(spec.Name); status != nil {
				detail.RestartCount += status.RestartCount
				if status.Ready {
					ready++
				}
			}
		}
		if selected != nil {
			detail.ContainerName = selected.Metadata.Name
			detail.CreatedAt = timestamp(selected.Metadata.CreationTimestamp)
			if status := selected.container(spec.Name); status != nil {
				status.apply(&detail)
			}
		} else if w.replicas() == 0 {
			detail.State, detail.HealthStatus = "stopped", "none"
		}
		if w.replicas() > 0 && ready >= w.replicas() {
			detail.State, detail.HealthStatus = "running", "healthy"
		} else if detail.State == "running" {
			detail.HealthStatus = "unhealthy"
		}
		detail.Health.Status = detail.HealthStatus
		results = append(results, serviceContainer{workload: w, pod: selected, name: spec.Name, detail: detail})
	}
	return results
}

func (p *podObject) container(name string) *containerStatus {
	for i := range p.Status.ContainerStatuses {
		if p.Status.ContainerStatuses[i].Name == name {
			return &p.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func (p *podObject) ready() bool {
	return slices.ContainsFunc(p.Status.Conditions, func(condition struct{ Type, Status string }) bool {
		return condition.Type == "Ready" && condition.Status == "True"
	})
}

func (s containerStatus) apply(detail *fleetprotocol.Detail) {
	detail.ImageID = s.ImageID
	switch {
	case s.State.Running != nil:
		detail.State = "running"
		detail.StartedAt = timestamp(s.State.Running.StartedAt)
	case s.State.Terminated != nil:
		detail.State, detail.HealthStatus = "exited", "unhealthy"
		detail.StartedAt = timestamp(s.State.Terminated.StartedAt)
		detail.FinishedAt = timestamp(s.State.Terminated.FinishedAt)
	case s.State.Waiting != nil:
		switch s.State.Waiting.Reason {
		case "CrashLoopBackOff", "Error", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "CreateContainerError":
			detail.State, detail.HealthStatus = "dead", "unhealthy"
		}
	}
}

func timestamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
