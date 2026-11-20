package diagnose

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
)

func claimClass(c *Ctx, pvc *corev1.PersistentVolumeClaim) (name string, explicit bool, sc *storagev1.StorageClass) {
	if pvc.Spec.StorageClassName != nil {
		name = *pvc.Spec.StorageClassName
		if name == "" {
			return "", true, nil
		}
		return name, true, c.S.StorageClass(name)
	}
	if d := c.S.DefaultStorageClass(); d != nil {
		return d.Name, false, d
	}
	return "", false, nil
}

func pvcEvents(c *Ctx, pvc *corev1.PersistentVolumeClaim) []*corev1.Event {
	return c.S.EventsFor("PersistentVolumeClaim", pvc.Namespace, pvc.Name, pvc.UID)
}

func pvcVerify(pvc *corev1.PersistentVolumeClaim) []string {
	return []string{fmt.Sprintf("kubectl describe pvc %s%s", pvc.Name, nsFlag(pvc.Namespace)), "kubectl get storageclass"}
}

func pendingPVC(c *Ctx, pvc *corev1.PersistentVolumeClaim) bool {
	return pvc.Status.Phase == corev1.ClaimPending && !c.S.Unavailable["storageclasses"]
}

func consumers(c *Ctx, pvc *corev1.PersistentVolumeClaim) []*corev1.Pod {
	var out []*corev1.Pod
	for i := range c.S.Pods {
		p := &c.S.Pods[i]
		if p.Namespace != pvc.Namespace {
			continue
		}
		for _, v := range p.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func pvcRules() []Rule {
	return []Rule{
		pvcRule("pvc-storageclass-missing", "storage", "The claim names a StorageClass that does not exist", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			name, explicit, sc := claimClass(c, pvc)
			if !pendingPVC(c, pvc) || !explicit || name == "" || sc != nil {
				return nil
			}
			var existing []string
			for _, s := range c.S.StorageClasses {
				existing = append(existing, s.Name)
			}
			return []Finding{{Severity: Error,
				Summary:  fmt.Sprintf("Pending: StorageClass %q does not exist", name),
				Cause:    "No provisioner will act on a claim whose StorageClass is missing, so it stays Pending forever (and pods using it stay unscheduled).",
				Evidence: []string{"spec.storageClassName: " + name, "status.phase: Pending", "StorageClasses in the cluster: " + orNone(existing)},
				Fix: []string{"spec.storageClassName is immutable: delete and recreate the claim with an existing class (or none, to use the default).",
					"Or create the StorageClass (the CSI driver for it must be installed)."},
				Verify: pvcVerify(pvc)}}
		}),
		pvcRule("pvc-no-default-storageclass", "storage", "The claim has no class and the cluster has no default StorageClass", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			if !pendingPVC(c, pvc) || pvc.Spec.StorageClassName != nil || c.S.DefaultStorageClass() != nil || pvc.Spec.VolumeName != "" {
				return nil
			}
			return []Finding{{Severity: Error,
				Summary:  "Pending: no storageClassName and no default StorageClass",
				Cause:    "A claim without spec.storageClassName uses the cluster's default class. There is none, so nothing provisions it.",
				Evidence: []string{"spec.storageClassName: <unset>", "no StorageClass has the annotation storageclass.kubernetes.io/is-default-class=true"},
				Fix: []string{"Mark a class as default: kubectl patch storageclass <name> -p '{\"metadata\":{\"annotations\":{\"storageclass.kubernetes.io/is-default-class\":\"true\"}}}' (since Kubernetes 1.28 existing claims pick it up),",
					"or set spec.storageClassName on the claim when you recreate it."},
				Verify: pvcVerify(pvc)}}
		}),
		pvcRule("pvc-no-matching-pv", "storage", "Static binding: no available PersistentVolume matches", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			if !pendingPVC(c, pvc) || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "" || c.S.Unavailable["persistentvolumes"] {
				return nil
			}
			want := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
			var ev []string
			ev = append(ev, fmt.Sprintf("spec.storageClassName: \"\" (static binding), requests storage=%s, accessModes=%v", formatQty(corev1.ResourceStorage, want), pvc.Spec.AccessModes))
			candidates := 0
			for _, pv := range c.S.PVs {
				if pv.Spec.StorageClassName != "" {
					continue
				}
				candidates++
				size := pv.Spec.Capacity[corev1.ResourceStorage]
				var why []string
				if pv.Status.Phase != corev1.VolumeAvailable {
					why = append(why, "phase "+string(pv.Status.Phase))
				}
				if size.Cmp(want) < 0 {
					why = append(why, "capacity "+formatQty(corev1.ResourceStorage, size))
				}
				for _, m := range pvc.Spec.AccessModes {
					if !containsMode(pv.Spec.AccessModes, m) {
						why = append(why, "lacks access mode "+string(m))
					}
				}
				if len(why) == 0 {
					return nil // a match exists; the binder just has not run yet
				}
				ev = append(ev, fmt.Sprintf("PV %s: %s", pv.Name, strings.Join(why, ", ")))
			}
			if candidates == 0 {
				ev = append(ev, "no PersistentVolume with an empty storageClassName exists")
			}
			return []Finding{{Severity: Error, Summary: "Pending: no available PersistentVolume matches this claim",
				Cause:    "With storageClassName \"\" nothing is provisioned dynamically; the claim waits for a pre-created PV that is Available, large enough and has the requested access modes.",
				Evidence: ev,
				Fix:      []string{"Create a matching PV, or recreate the claim with a StorageClass to get dynamic provisioning."},
				Verify:   []string{"kubectl get pv", fmt.Sprintf("kubectl describe pvc %s%s", pvc.Name, nsFlag(pvc.Namespace))}}}
		}),
		pvcRule("pvc-provisioning-failed", "storage", "The provisioner failed or is not responding", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			if pvc.Status.Phase != corev1.ClaimPending {
				return nil
			}
			evs := pvcEvents(c, pvc)
			if e := lastEvent(matchingEvents(evs, "", "ProvisioningFailed")); e != nil {
				return []Finding{{Severity: Error, Summary: "Pending: provisioning failed: " + oneLine(e.Message, 100),
					Cause:    "The StorageClass's provisioner tried to create a volume and the storage backend refused.",
					Evidence: []string{describeEvent(c.S.Now, e)},
					Fix:      []string{"The event message is the backend's error (quota, permissions of the CSI driver's cloud identity, an unsupported parameter in the StorageClass). Fix that and the provisioner retries on its own."},
					Verify:   pvcVerify(pvc)}}
			}
			ext := lastEvent(matchingEvents(evs, "", "ExternalProvisioning"))
			if ext != nil && c.S.Now.Sub(pvc.CreationTimestamp.Time) > 5*time.Minute {
				name, _, sc := claimClass(c, pvc)
				prov := ""
				if sc != nil {
					prov = sc.Provisioner
				}
				return []Finding{{Severity: Error, Summary: fmt.Sprintf("Pending for %s: provisioner %s is not acting on it", age(c.S.Now, pvc.CreationTimestamp.Time), prov),
					Cause:    "The claim has only 'waiting for a volume to be created' events. The external provisioner named by the StorageClass is not running, not elected leader, or cannot reach the API server.",
					Evidence: []string{"StorageClass " + name + " provisioner: " + prov, describeEvent(c.S.Now, ext)},
					Fix:      []string{"Check the CSI controller pods for this driver (often in kube-system) and their logs."},
					Verify:   []string{"kubectl get pods -A | grep -i csi", "kubectl get csidrivers"}}}
			}
			return nil
		}),
		pvcRule("pvc-waiting-for-consumer", "storage", "WaitForFirstConsumer: the claim binds when a pod is scheduled", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			_, _, sc := claimClass(c, pvc)
			if pvc.Status.Phase != corev1.ClaimPending || sc == nil || sc.VolumeBindingMode == nil || *sc.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
				return nil
			}
			users := consumers(c, pvc)
			if len(users) == 0 {
				return []Finding{{Severity: Info, Summary: "Pending is expected: no pod uses this claim yet (WaitForFirstConsumer)",
					Cause:    "StorageClass " + sc.Name + " uses volumeBindingMode WaitForFirstConsumer, so the volume is created only after a pod using it is scheduled, in that pod's zone.",
					Evidence: []string{"StorageClass " + sc.Name + ": volumeBindingMode=WaitForFirstConsumer", "no pod in " + pvc.Namespace + " mounts this claim"},
					Fix:      []string{"Nothing to fix unless you expected a pod to use it."},
					Verify:   pvcVerify(pvc)}}
			}
			var names []string
			for _, p := range users {
				if unscheduled(p) {
					names = append(names, "pod/"+p.Name)
				}
			}
			if len(names) == 0 {
				return nil
			}
			return []Finding{{Severity: Warning, Summary: "Pending: waiting for its pod to be scheduled (WaitForFirstConsumer)",
				Cause:    "The volume will be created once its pod is scheduled, and the pod is not scheduled yet. The pod's scheduling problem is the real cause.",
				Evidence: []string{"StorageClass " + sc.Name + ": volumeBindingMode=WaitForFirstConsumer", "unscheduled consumers: " + strings.Join(names, ", ")},
				Fix:      []string{"Run kubectl why on the pod: " + names[0]},
				Verify:   pvcVerify(pvc)}}
		}),
		pvcRule("pvc-lost", "storage", "The claim lost its PersistentVolume", func(c *Ctx, pvc *corev1.PersistentVolumeClaim) []Finding {
			if pvc.Status.Phase != corev1.ClaimLost {
				return nil
			}
			return []Finding{{Severity: Error, Summary: fmt.Sprintf("Lost: PersistentVolume %s no longer exists", pvc.Spec.VolumeName),
				Cause:    "The claim was bound to a PersistentVolume that has been deleted. The data may be gone; pods using the claim cannot start.",
				Evidence: []string{"status.phase: Lost", "spec.volumeName: " + pvc.Spec.VolumeName},
				Fix:      []string{"Restore the PV (from a backup or by recreating it with the same name and claimRef), or delete and recreate the claim."},
				Verify:   []string{"kubectl get pv " + pvc.Spec.VolumeName}}}
		}),
	}
}

func containsMode(modes []corev1.PersistentVolumeAccessMode, m corev1.PersistentVolumeAccessMode) bool {
	for _, x := range modes {
		if x == m {
			return true
		}
	}
	return false
}

// volumeRules are the pod side of storage problems.
func volumeRules() []Rule {
	return []Rule{
		podRule("pod-pvc-missing", "scheduling", "The pod mounts a PersistentVolumeClaim that does not exist", func(c *Ctx, p *corev1.Pod) []Finding {
			if terminal(p) || c.S.Unavailable["persistentvolumeclaims"] {
				return nil
			}
			var out []Finding
			for _, v := range p.Spec.Volumes {
				if v.PersistentVolumeClaim == nil || c.S.PVC(p.Namespace, v.PersistentVolumeClaim.ClaimName) != nil {
					continue
				}
				name := v.PersistentVolumeClaim.ClaimName
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("Pending: PersistentVolumeClaim %q does not exist", name),
					Cause:    "The scheduler will not place a pod whose claim is missing.",
					Evidence: append([]string{fmt.Sprintf("spec.volumes[%s].persistentVolumeClaim.claimName: %s", v.Name, name), "no such claim in namespace " + p.Namespace}, schedulerSays(c, p)...),
					Fix:      []string{"Create the claim, or fix the claimName (for a StatefulSet the claim is <volumeClaimTemplate>-<pod name>)."},
					Verify:   []string{fmt.Sprintf("kubectl get pvc%s", nsFlag(p.Namespace))}})
			}
			return out
		}),
		podRule("pod-pvc-unbound", "scheduling", "The pod waits for a PersistentVolumeClaim that is not bound", func(c *Ctx, p *corev1.Pod) []Finding {
			if !unscheduled(p) {
				return nil
			}
			var out []Finding
			for _, v := range p.Spec.Volumes {
				if v.PersistentVolumeClaim == nil {
					continue
				}
				pvc := c.S.PVC(p.Namespace, v.PersistentVolumeClaim.ClaimName)
				if pvc == nil || pvc.Status.Phase != corev1.ClaimPending {
					continue
				}
				_, _, sc := claimClass(c, pvc)
				if sc != nil && sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
					continue // binds after scheduling; any other scheduling rule is the cause
				}
				ev := []string{fmt.Sprintf("spec.volumes[%s] -> pvc/%s: status.phase=Pending", v.Name, pvc.Name)}
				for _, r := range pvcRules() {
					for _, f := range r.check(c, pvc) {
						if f.Severity != Info {
							ev = append(ev, "pvc/"+pvc.Name+": "+f.Summary)
						}
					}
				}
				ev = append(ev, schedulerSays(c, p)...)
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("Pending: PersistentVolumeClaim %q is not bound", pvc.Name),
					Cause:    "With Immediate volume binding the pod cannot be scheduled until its claim is bound to a volume.",
					Evidence: ev,
					Fix:      []string{"Fix the claim first: kubectl why pvc/" + pvc.Name + nsFlag(p.Namespace)},
					Verify:   pvcVerify(pvc)})
			}
			return out
		}),
	}
}
