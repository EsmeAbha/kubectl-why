package integration

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	ns      = "why-e2e"
	quotaNS = "why-quota"
)

// realQuotaError is the message the API server's ResourceQuota admission returned when the
// suite tried to create a pod over quota. The Deployment's ReplicaFailure condition is then
// written with this exact message, as the ReplicaSet controller would.
var realQuotaError string

func q(s string) resource.Quantity { return resource.MustParse(s) }

func rl(kv ...string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = q(kv[i+1])
	}
	return out
}

func pod(name string, labels map[string]string, mut func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "ghcr.io/acme/app:1.0.0"}}},
	}
	if mut != nil {
		mut(p)
	}
	return p
}

func node(name string, labels map[string]string, taints []corev1.Taint, ready corev1.NodeCondition) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Taints: taints},
		Status: corev1.NodeStatus{
			Capacity:    rl("cpu", "2", "memory", "4Gi", "pods", "110"),
			Allocatable: rl("cpu", "2", "memory", "4Gi", "pods", "110"),
			Conditions:  []corev1.NodeCondition{ready},
		},
	}
}

func ready() corev1.NodeCondition {
	now := metav1.Now()
	return corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", Message: "kubelet is posting ready status", LastHeartbeatTime: now, LastTransitionTime: now}
}

func createScenarios(ctx context.Context) error {
	core := admin.CoreV1()
	for _, n := range []string{ns, quotaNS} {
		if _, err := core.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}, metav1.CreateOptions{}); err != nil {
			return err
		}
		// No kube-controller-manager, so no "default" ServiceAccount: create it, or the
		// ServiceAccount admission plugin rejects every pod.
		if _, err := core.ServiceAccounts(n).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, metav1.CreateOptions{}); err != nil {
			return err
		}
	}

	// ---- nodes (status written through the status subresource, as kubelets do) ----
	notReady := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady",
		Message:           "container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: cni plugin not initialized",
		LastHeartbeatTime: metav1.Now(), LastTransitionTime: metav1.NewTime(time.Now().Add(-10 * time.Minute))}
	for _, n := range []*corev1.Node{
		node("node-a", map[string]string{"topology.kubernetes.io/zone": "eu-1a", "disktype": "hdd"}, nil, ready()),
		node("node-b", map[string]string{"topology.kubernetes.io/zone": "eu-1b", "disktype": "hdd"},
			[]corev1.Taint{{Key: "dedicated", Value: "db", Effect: corev1.TaintEffectNoSchedule}}, ready()),
		// The node lifecycle controller would add the not-ready taint; there is none here, so the test does.
		node("node-c", map[string]string{"topology.kubernetes.io/zone": "eu-1c", "disktype": "hdd"},
			[]corev1.Taint{{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoSchedule}}, notReady),
	} {
		status := n.Status
		created, err := core.Nodes().Create(ctx, n, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		created.Status = status
		updated, err := core.Nodes().UpdateStatus(ctx, created, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("node status %s: %w", n.Name, err)
		}
		// The API server's TaintNodesByCondition admission plugin taints every new Node with
		// node.kubernetes.io/not-ready:NoSchedule; the node lifecycle controller removes it once
		// the kubelet reports Ready. There is no controller here, so do what it would do.
		if status.Conditions[0].Status == corev1.ConditionTrue {
			var keep []corev1.Taint
			for _, t := range updated.Spec.Taints {
				if t.Key != "node.kubernetes.io/not-ready" {
					keep = append(keep, t)
				}
			}
			updated.Spec.Taints = keep
			if _, err := core.Nodes().Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
				return fmt.Errorf("node taints %s: %w", n.Name, err)
			}
		}
	}

	// ---- config objects that exist ----
	if _, err := core.Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db-creds"}, StringData: map[string]string{"password": "not-a-real-password"}}, metav1.CreateOptions{}); err != nil {
		return err
	}
	pvcClass := "fast-ssd" // no such StorageClass
	if _, err := core.PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-postgres-0"},
		Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &pvcClass, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: rl("storage", "10Gi")}},
	}, metav1.CreateOptions{}); err != nil {
		return err
	}

	// ---- pods the API server accepts and nothing schedules: real scheduling problems ----
	pods := []*corev1.Pod{
		pod("too-big", nil, func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Requests = rl("cpu", "8", "memory", "1Gi") }),
		pod("needs-ssd", nil, func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"disktype": "ssd"} }),
		pod("bad-affinity", nil, func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"mars-1a"}}}}}}}}
		}),
		pod("db-0", nil, func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"topology.kubernetes.io/zone": "eu-1b"} }),
		pod("payments", nil, func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "payments-config"}}}}
			c.Env = []corev1.EnvVar{{Name: "DB_URL", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}, Key: "url"}}}}
		}),
		pod("postgres-0", nil, func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-postgres-0"}}}}
		}),
	}
	for _, p := range pods {
		if _, err := core.Pods(ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("pod %s: %w", p.Name, err)
		}
	}

	// ---- services ----
	httpPort := func(p *corev1.Pod) {
		p.Spec.NodeName = "node-a"
		p.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}
	}
	for _, svc := range []*corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "frontend"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "webapp"}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "web-metrics"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 9090, TargetPort: intstr.FromString("metrics")}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "web-ok"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromString("http")}}}},
	} {
		if _, err := core.Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			return err
		}
	}

	// ---- kubelet-side states, written through pods/status ----
	started := metav1.NewTime(time.Now().Add(-90 * time.Second))
	finished := metav1.NewTime(time.Now().Add(-85 * time.Second))
	type kubeletPod struct {
		p      *corev1.Pod
		status corev1.PodStatus
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}
	kps := []kubeletPod{
		{pod("web-1", map[string]string{"app": "web"}, httpPort), corev1.PodStatus{Phase: corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}, {Type: corev1.PodScheduled, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: "ghcr.io/acme/app:1.0.0", ImageID: "x", Ready: true, Started: ptr.To(true), State: running}}}},
		{pod("checkout", nil, func(p *corev1.Pod) { p.Spec.NodeName = "node-a" }), corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: "ghcr.io/acme/app:1.0.0", ImageID: "x", RestartCount: 6,
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 2m40s restarting failed container=app"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", StartedAt: started, FinishedAt: finished}}}}}},
		{pod("indexer", nil, func(p *corev1.Pod) {
			p.Spec.NodeName = "node-a"
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: rl("memory", "256Mi"), Limits: rl("memory", "512Mi")}
		}), corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: "ghcr.io/acme/app:1.0.0", ImageID: "x", RestartCount: 4,
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", StartedAt: started, FinishedAt: finished}}}}}},
		{pod("puller", nil, func(p *corev1.Pod) { p.Spec.NodeName = "node-a"; p.Spec.Containers[0].Image = "nginx:1.99.0" }), corev1.PodStatus{Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: "nginx:1.99.0",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: `Back-off pulling image "nginx:1.99.0"`}}}}}},
		{pod("api-ready", nil, func(p *corev1.Pod) {
			p.Spec.NodeName = "node-a"
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}
			p.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromString("http")}}, PeriodSeconds: 5}
		}), corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: "ghcr.io/acme/app:1.0.0", ImageID: "x", Started: ptr.To(true), State: running}}}},
	}

	// ---- a Deployment whose rollout is stuck on a bad tag ----
	dep, err := admin.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api"},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "ghcr.io/acme/api:2.0.0-rc1"}}}}},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 2, UpdatedReplicas: 2, UnavailableReplicas: 2,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", Message: "Deployment does not have minimum availability.", LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", Message: `ReplicaSet "api-7c5d9f8b6" has timed out progressing.`, LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()},
		}}
	if _, err := admin.AppsV1().Deployments(ns).UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("deployment status: %w", err)
	}
	ctrl := true
	rs, err := admin.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "api-7c5d9f8b6", Labels: map[string]string{"app": "api", "pod-template-hash": "7c5d9f8b6"}, Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "api", UID: dep.UID, Controller: &ctrl}}},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](2), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api", "pod-template-hash": "7c5d9f8b6"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", "pod-template-hash": "7c5d9f8b6"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "ghcr.io/acme/api:2.0.0-rc1"}}}}},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	for _, name := range []string{"api-7c5d9f8b6-aaaaa", "api-7c5d9f8b6-bbbbb"} {
		p := pod(name, map[string]string{"app": "api", "pod-template-hash": "7c5d9f8b6"}, func(p *corev1.Pod) {
			p.Spec.NodeName = "node-a"
			p.Spec.Containers[0].Name = "api"
			p.Spec.Containers[0].Image = "ghcr.io/acme/api:2.0.0-rc1"
			p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &ctrl}}
		})
		kps = append(kps, kubeletPod{p, corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: "api", Image: "ghcr.io/acme/api:2.0.0-rc1",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull",
				Message: `rpc error: code = NotFound desc = failed to pull and unpack image "ghcr.io/acme/api:2.0.0-rc1": failed to resolve reference "ghcr.io/acme/api:2.0.0-rc1": ghcr.io/acme/api:2.0.0-rc1: not found`}}}}}})
	}
	if _, err := admin.PolicyV1().PodDisruptionBudgets(ns).Create(ctx, &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "api"},
		Spec:       policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
	}, metav1.CreateOptions{}); err != nil {
		return err
	}

	for _, kp := range kps {
		created, err := core.Pods(ns).Create(ctx, kp.p, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("pod %s: %w", kp.p.Name, err)
		}
		created.Status = kp.status
		if _, err := core.Pods(ns).UpdateStatus(ctx, created, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("pod status %s: %w", kp.p.Name, err)
		}
	}

	// Kubelet events, as the kubelet records them.
	i := 0
	for _, e := range []struct{ pod, reason, typ, msg, field string }{
		{"puller", "Failed", "Warning", `Failed to pull image "nginx:1.99.0": rpc error: code = NotFound desc = failed to pull and unpack image "docker.io/library/nginx:1.99.0": failed to resolve reference "docker.io/library/nginx:1.99.0": docker.io/library/nginx:1.99.0: not found`, "spec.containers{app}"},
		{"api-ready", "Unhealthy", "Warning", "Readiness probe failed: HTTP probe failed with statuscode: 503", "spec.containers{app}"},
		{"api-7c5d9f8b6-aaaaa", "Failed", "Warning", `Failed to pull image "ghcr.io/acme/api:2.0.0-rc1": rpc error: code = NotFound desc = failed to pull and unpack image "ghcr.io/acme/api:2.0.0-rc1": failed to resolve reference "ghcr.io/acme/api:2.0.0-rc1": ghcr.io/acme/api:2.0.0-rc1: not found`, "spec.containers{api}"},
		{"api-7c5d9f8b6-aaaaa", "Failed", "Warning", "Error: ErrImagePull", "spec.containers{api}"},
		{"api-7c5d9f8b6-aaaaa", "BackOff", "Normal", `Back-off pulling image "ghcr.io/acme/api:2.0.0-rc1"`, "spec.containers{api}"},
	} {
		i++
		p, err := core.Pods(ns).Get(ctx, e.pod, metav1.GetOptions{})
		if err != nil {
			return err
		}
		now := metav1.Now()
		if _, err := core.Events(ns).Create(ctx, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("%s.%d%03d", e.pod, time.Now().UnixNano(), i)}, // index: Windows' clock is coarse
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: e.pod, UID: p.UID, APIVersion: "v1", FieldPath: e.field},
			Reason:         e.reason, Type: e.typ, Message: e.msg, Count: 5, FirstTimestamp: now, LastTimestamp: now,
			Source: corev1.EventSource{Component: "kubelet", Host: "node-a"},
		}, metav1.CreateOptions{}); err != nil {
			return err
		}
	}

	// ---- quota: real admission rejection, then the Deployment that suffers from it ----
	quota, err := core.ResourceQuotas(quotaNS).Create(ctx, &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "compute"},
		Spec:       corev1.ResourceQuotaSpec{Hard: rl("requests.cpu", "1", "pods", "10")},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	// No ResourceQuota controller: write the usage it would have computed.
	quota.Status = corev1.ResourceQuotaStatus{Hard: rl("requests.cpu", "1", "pods", "10"), Used: rl("requests.cpu", "1", "pods", "2")}
	if _, err := core.ResourceQuotas(quotaNS).UpdateStatus(ctx, quota, metav1.UpdateOptions{}); err != nil {
		return err
	}
	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "reports"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "reports", Image: "ghcr.io/acme/reports:1.0.0", Resources: corev1.ResourceRequirements{Requests: rl("cpu", "500m")}}}}}
	_, err = core.Pods(quotaNS).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reports-7f8d9c6b5-x1", Labels: tmpl.Labels}, Spec: tmpl.Spec}, metav1.CreateOptions{})
	if err == nil {
		return fmt.Errorf("expected the API server's quota admission to reject the pod")
	}
	realQuotaError = err.Error()
	rep, err := admin.AppsV1().Deployments(quotaNS).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "reports"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2), Selector: &metav1.LabelSelector{MatchLabels: tmpl.Labels}, Template: tmpl},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	rep.Status = appsv1.DeploymentStatus{ObservedGeneration: rep.Generation, Conditions: []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: realQuotaError, LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()}}}
	if _, err := admin.AppsV1().Deployments(quotaNS).UpdateStatus(ctx, rep, metav1.UpdateOptions{}); err != nil {
		return err
	}
	return nil
}
