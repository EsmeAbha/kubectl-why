package cluster

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Options controls what Collect lists.
type Options struct {
	// Namespace to list namespaced kinds in; "" lists all namespaces.
	Namespace string
	// PodFieldSelector narrows the pod list (used for node/<name>: spec.nodeName=<name>).
	PodFieldSelector string
	// Now overrides the clock (tests).
	Now time.Time
}

// Collect lists every kind the rules use, once each and in parallel. A list that fails
// with Forbidden or NotFound (an API the cluster does not serve) is recorded in
// Snapshot.Warnings and Snapshot.Unavailable and does not fail the whole run: a partial
// answer with a clear warning is more useful than none. Any other error is returned.
func Collect(ctx context.Context, cs kubernetes.Interface, opt Options) (*Snapshot, error) {
	ns := opt.Namespace
	s := &Snapshot{Namespace: ns, Now: opt.Now, Unavailable: map[string]bool{}}
	if s.Now.IsZero() {
		s.Now = time.Now()
	}
	var mu sync.Mutex
	parent := ctx
	g, ctx := errgroup.WithContext(ctx)
	list := func(kind string, f func() error) {
		g.Go(func() error {
			err := f()
			if err == nil {
				return nil
			}
			if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err) {
				mu.Lock()
				s.Warnings = append(s.Warnings, fmt.Sprintf("could not list %s: %v (checks that need them were skipped)", kind, apierrors.ReasonForError(err)))
				s.Unavailable[kind] = true
				mu.Unlock()
				return nil
			}
			return fmt.Errorf("list %s: %w", kind, err)
		})
	}
	all := metav1.ListOptions{}

	list("pods", func() error {
		l, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{FieldSelector: opt.PodFieldSelector})
		if err == nil {
			s.Pods = l.Items
		}
		return err
	})
	list("nodes", func() error {
		l, err := cs.CoreV1().Nodes().List(ctx, all)
		if err == nil {
			s.Nodes = l.Items
		}
		return err
	})
	list("events", func() error {
		l, err := cs.CoreV1().Events(ns).List(ctx, all)
		if err == nil {
			s.Events = l.Items
		}
		return err
	})
	list("persistentvolumeclaims", func() error {
		l, err := cs.CoreV1().PersistentVolumeClaims(ns).List(ctx, all)
		if err == nil {
			s.PVCs = l.Items
		}
		return err
	})
	list("persistentvolumes", func() error {
		l, err := cs.CoreV1().PersistentVolumes().List(ctx, all)
		if err == nil {
			s.PVs = l.Items
		}
		return err
	})
	list("storageclasses", func() error {
		l, err := cs.StorageV1().StorageClasses().List(ctx, all)
		if err == nil {
			s.StorageClasses = l.Items
		}
		return err
	})
	list("configmaps", func() error {
		l, err := cs.CoreV1().ConfigMaps(ns).List(ctx, all)
		if err == nil {
			s.ConfigMaps = l.Items
		}
		return err
	})
	list("services", func() error {
		l, err := cs.CoreV1().Services(ns).List(ctx, all)
		if err == nil {
			s.Services = l.Items
		}
		return err
	})
	list("endpointslices", func() error {
		l, err := cs.DiscoveryV1().EndpointSlices(ns).List(ctx, all)
		if err == nil {
			s.EndpointSlices = l.Items
		}
		return err
	})
	list("deployments", func() error {
		l, err := cs.AppsV1().Deployments(ns).List(ctx, all)
		if err == nil {
			s.Deployments = l.Items
		}
		return err
	})
	list("replicasets", func() error {
		l, err := cs.AppsV1().ReplicaSets(ns).List(ctx, all)
		if err == nil {
			s.ReplicaSets = l.Items
		}
		return err
	})
	list("poddisruptionbudgets", func() error {
		l, err := cs.PolicyV1().PodDisruptionBudgets(ns).List(ctx, all)
		if err == nil {
			s.PDBs = l.Items
		}
		return err
	})
	list("resourcequotas", func() error {
		l, err := cs.CoreV1().ResourceQuotas(ns).List(ctx, all)
		if err == nil {
			s.Quotas = l.Items
		}
		return err
	})
	list("limitranges", func() error {
		l, err := cs.CoreV1().LimitRanges(ns).List(ctx, all)
		if err == nil {
			s.LimitRanges = l.Items
		}
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}

	// The errgroup context is cancelled once Wait returns, so the lazy getters use the
	// caller's context instead.
	base := context.WithoutCancel(parent)
	s.Secret = func(namespace, name string) (*corev1.Secret, error) {
		c, cancel := context.WithTimeout(base, 10*time.Second)
		defer cancel()
		return cs.CoreV1().Secrets(namespace).Get(c, name, metav1.GetOptions{})
	}
	s.Logs = func(namespace, pod, container string, previous bool, tail int64) (string, error) {
		c, cancel := context.WithTimeout(base, 10*time.Second)
		defer cancel()
		limit := int64(64 << 10)
		b, err := cs.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
			Container: container, Previous: previous, TailLines: &tail, LimitBytes: &limit,
		}).DoRaw(c)
		return string(b), err
	}
	s.Index()
	return s, nil
}
