// Package cluster holds a read-only snapshot of the objects kubectl-why reasons about,
// and the collector that fills it from the API server with one list call per kind.
package cluster

import (
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// SecretGetter returns one Secret, or an error. Secrets are fetched by name, only when a
// pod references them, so kubectl-why never lists (and holds) every Secret in a namespace.
type SecretGetter func(namespace, name string) (*corev1.Secret, error)

// LogGetter returns the last lines of a container's log. previous=true asks for the
// last terminated instance, like `kubectl logs --previous`.
type LogGetter func(namespace, pod, container string, previous bool, tail int64) (string, error)

// Snapshot is everything the rules look at. Rules never call the API server themselves,
// except through Secret and Logs, which the collector wires up.
type Snapshot struct {
	// Namespace is the namespace that was listed; "" means all namespaces.
	Namespace string
	Now       time.Time

	Pods           []corev1.Pod
	Nodes          []corev1.Node
	Events         []corev1.Event
	PVCs           []corev1.PersistentVolumeClaim
	PVs            []corev1.PersistentVolume
	StorageClasses []storagev1.StorageClass
	ConfigMaps     []corev1.ConfigMap
	Services       []corev1.Service
	EndpointSlices []discoveryv1.EndpointSlice
	Deployments    []appsv1.Deployment
	ReplicaSets    []appsv1.ReplicaSet
	PDBs           []policyv1.PodDisruptionBudget
	Quotas         []corev1.ResourceQuota
	LimitRanges    []corev1.LimitRange

	// Warnings lists what could not be read (for example a list that was forbidden), so the
	// output can say which checks were skipped instead of silently reporting "healthy".
	Warnings []string

	Secret SecretGetter
	Logs   LogGetter

	// Unavailable records kinds that could not be listed, so rules can skip checks that would
	// otherwise report false positives ("ConfigMap missing" when we simply could not read them).
	Unavailable map[string]bool

	indexed    bool
	configMaps map[string]*corev1.ConfigMap
	pvcs       map[string]*corev1.PersistentVolumeClaim
	nodes      map[string]*corev1.Node
	classes    map[string]*storagev1.StorageClass
	eventsByID map[types.UID][]*corev1.Event
	eventsByNm map[string][]*corev1.Event
	podsByNode map[string][]*corev1.Pod
	secrets    map[string]secretResult
}

type secretResult struct {
	s   *corev1.Secret
	err error
}

func key(ns, name string) string { return ns + "/" + name }

// Index builds the lookup maps. It is called lazily by every accessor.
func (s *Snapshot) Index() {
	if s.indexed {
		return
	}
	s.indexed = true
	if s.Now.IsZero() {
		s.Now = time.Now()
	}
	s.configMaps = map[string]*corev1.ConfigMap{}
	for i := range s.ConfigMaps {
		c := &s.ConfigMaps[i]
		s.configMaps[key(c.Namespace, c.Name)] = c
	}
	s.pvcs = map[string]*corev1.PersistentVolumeClaim{}
	for i := range s.PVCs {
		c := &s.PVCs[i]
		s.pvcs[key(c.Namespace, c.Name)] = c
	}
	s.nodes = map[string]*corev1.Node{}
	for i := range s.Nodes {
		s.nodes[s.Nodes[i].Name] = &s.Nodes[i]
	}
	s.classes = map[string]*storagev1.StorageClass{}
	for i := range s.StorageClasses {
		s.classes[s.StorageClasses[i].Name] = &s.StorageClasses[i]
	}
	s.eventsByID = map[types.UID][]*corev1.Event{}
	s.eventsByNm = map[string][]*corev1.Event{}
	sort.SliceStable(s.Events, func(i, j int) bool { return EventTime(&s.Events[i]).Before(EventTime(&s.Events[j])) })
	for i := range s.Events {
		e := &s.Events[i]
		if e.InvolvedObject.UID != "" {
			s.eventsByID[e.InvolvedObject.UID] = append(s.eventsByID[e.InvolvedObject.UID], e)
		}
		k := e.InvolvedObject.Kind + "/" + key(e.InvolvedObject.Namespace, e.InvolvedObject.Name)
		s.eventsByNm[k] = append(s.eventsByNm[k], e)
	}
	s.podsByNode = map[string][]*corev1.Pod{}
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Spec.NodeName != "" {
			s.podsByNode[p.Spec.NodeName] = append(s.podsByNode[p.Spec.NodeName], p)
		}
	}
	s.secrets = map[string]secretResult{}
}

// EventTime is the best timestamp an event has (events.k8s.io writes eventTime, the
// older core recorders write lastTimestamp).
func EventTime(e *corev1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	default:
		return e.CreationTimestamp.Time
	}
}

// ConfigMap returns the named ConfigMap, or nil.
func (s *Snapshot) ConfigMap(ns, name string) *corev1.ConfigMap {
	s.Index()
	return s.configMaps[key(ns, name)]
}

// PVC returns the named claim, or nil.
func (s *Snapshot) PVC(ns, name string) *corev1.PersistentVolumeClaim {
	s.Index()
	return s.pvcs[key(ns, name)]
}

// Node returns the named node, or nil.
func (s *Snapshot) Node(name string) *corev1.Node {
	s.Index()
	return s.nodes[name]
}

// StorageClass returns the named class, or nil.
func (s *Snapshot) StorageClass(name string) *storagev1.StorageClass {
	s.Index()
	return s.classes[name]
}

// DefaultStorageClass returns the class marked as default, or nil.
func (s *Snapshot) DefaultStorageClass() *storagev1.StorageClass {
	for i := range s.StorageClasses {
		a := s.StorageClasses[i].Annotations
		if a["storageclass.kubernetes.io/is-default-class"] == "true" || a["storageclass.beta.kubernetes.io/is-default-class"] == "true" {
			return &s.StorageClasses[i]
		}
	}
	return nil
}

// EventsFor returns the events about one object, oldest first. Events are matched by UID
// when they carry one, and by kind/namespace/name otherwise, so events about an earlier
// object with the same name are not mixed in.
func (s *Snapshot) EventsFor(kind, ns, name string, uid types.UID) []*corev1.Event {
	s.Index()
	all := s.eventsByNm[kind+"/"+key(ns, name)]
	if uid == "" {
		return all
	}
	out := make([]*corev1.Event, 0, len(all))
	for _, e := range all {
		if e.InvolvedObject.UID == "" || e.InvolvedObject.UID == uid {
			out = append(out, e)
		}
	}
	return out
}

// PodsOnNode returns the pods bound to a node.
func (s *Snapshot) PodsOnNode(node string) []*corev1.Pod {
	s.Index()
	return s.podsByNode[node]
}

// PodsMatching returns the pods in ns whose labels match sel.
func (s *Snapshot) PodsMatching(ns string, sel labels.Selector) []*corev1.Pod {
	var out []*corev1.Pod
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Namespace == ns && sel.Matches(labels.Set(p.Labels)) {
			out = append(out, p)
		}
	}
	return out
}

// GetSecret fetches a Secret once and caches the answer (including "not found").
func (s *Snapshot) GetSecret(ns, name string) (*corev1.Secret, error) {
	s.Index()
	k := key(ns, name)
	if r, ok := s.secrets[k]; ok {
		return r.s, r.err
	}
	if s.Secret == nil {
		return nil, ErrNoSecretAccess
	}
	sec, err := s.Secret(ns, name)
	s.secrets[k] = secretResult{sec, err}
	return sec, err
}

// ErrNoSecretAccess is returned when the snapshot has no way to read Secrets.
var ErrNoSecretAccess = errString("secrets cannot be read")

type errString string

func (e errString) Error() string { return string(e) }
