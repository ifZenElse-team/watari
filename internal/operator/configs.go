package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// Configuration generations.
//
// The instance and the controller read their configuration from a ConfigMap
// and reload it when it changes. The operator renders it in the format of
// its own version, but the pods are replaced later: the controller
// Deployment by a rolling update, the instances by a rollout that by default
// waits for a manual promotion (hours). A pod of the previous version must
// never read a file of the next one: it may not know the new keys or values,
// and although a running process only refuses the reload, a container that
// restarts in place would not start.
//
// So the ConfigMap name carries the generation of the operator that renders
// it (configGeneration: its image and build version), and the pod template
// names the ConfigMap. Pods started from an earlier template keep reading
// the ConfigMap of their generation, which nobody writes any more (it is
// frozen); pods of the current template read the current one, which the
// operator keeps in line with spec, so within one generation a change of
// spec is still reloaded without a restart. A name changes only together
// with the operator, that is, with an ordinary rollout of the new template.
//
// A superseded ConfigMap is remembered in an annotation of the workload
// (AnnPreviousConfigs) and deleted when no pod can read it any more
// (previousConfigs, retireConfigs). The operator cannot read pods; it judges
// by the status of the Deployment and the StatefulSet and, for the instances
// (which may be DaemonSet pods, managed by the controller), by the
// controller's rollout report.

// configGeneration identifies the build of the operator that renders the
// configurations: 10 hex characters of the hash of its image and version.
func configGeneration(image, version string) string {
	sum := sha256.Sum256([]byte(image + "\x00" + version))
	return hex.EncodeToString(sum[:])[:10]
}

// copiesCM is the name of the instance ConfigMap of this generation.
func (in *renderInput) copiesCM() string { return generationName(in.n.copiesConfig(), in.configGen) }

// controllerCM is the name of the controller ConfigMap of this generation.
func (in *renderInput) controllerCM() string {
	return generationName(in.n.controllerConfig(), in.configGen)
}

func generationName(base, gen string) string {
	if gen == "" {
		return base
	}
	return base + "-" + gen
}

// configVolume returns the ConfigMap that the volume "config" of a pod
// template mounts ("": none).
func configVolume(template json.RawMessage) string {
	var t struct {
		Spec struct {
			Volumes []struct {
				Name      string `json:"name"`
				ConfigMap *struct {
					Name string `json:"name"`
				} `json:"configMap"`
			} `json:"volumes"`
		} `json:"spec"`
	}
	if len(template) == 0 || json.Unmarshal(template, &t) != nil {
		return ""
	}
	for _, v := range t.Spec.Volumes {
		if v.Name == "config" && v.ConfigMap != nil {
			return v.ConfigMap.Name
		}
	}
	return ""
}

// previousConfigs is the list of ConfigMaps that pods of a workload may
// still read besides cur: those remembered in its annotation plus the one
// its live template mounts (it is superseded by this reconciliation).
func previousConfigs(ex *existing, cur string) []string {
	var out []string
	for _, name := range append(strings.Split(ex.Metadata.Annotations[AnnPreviousConfigs], ","), configVolume(ex.Spec.Template)) {
		if name = strings.TrimSpace(name); name != "" && name != cur && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// workloadSettled reports whether every pod of a StatefulSet or Deployment
// was created from its live template and that template mounts cur.
func workloadSettled(ex *existing, cur string) bool {
	return configVolume(ex.Spec.Template) == cur &&
		ex.Status.ObservedGeneration >= ex.Metadata.Generation &&
		ex.Status.UpdatedReplicas == ex.Status.Replicas
}

// instancesSettled reports whether the controller, asked in this
// reconciliation, sees every instance (StatefulSet and DaemonSet pods) on
// the live pod template of the StatefulSet and nothing in progress. Anything
// short of that (no answer, another target, a rollout, a mode switch) is
// "not settled": the previous configurations stay.
func instancesSettled(sts *existing, rep *engineReport) bool {
	if rep == nil || rep.Changing || rep.Rollout.Target == nil {
		return false
	}
	ro := rep.Rollout
	return (ro.Phase == controller.RolloutIdle || ro.Phase == controller.RolloutDone) &&
		ro.Updated == ro.Total &&
		ro.Target.Hash != "" && ro.Target.Hash == controller.TemplateHash(sts.Spec.Template)
}

// retireConfigs deletes the superseded ConfigMaps of an Egress and returns
// those that are still to be deleted (the deletion failed). A ConfigMap that
// is gone or does not belong to this Egress is forgotten, never deleted.
func (o *Operator) retireConfigs(ctx context.Context, eg *v1.Egress, in *renderInput, list []string) []string {
	var left []string
	for _, name := range list {
		if name == in.copiesCM() || name == in.controllerCM() {
			continue
		}
		path := kube.Path("", "v1", in.n.ns, "configmaps", name)
		var ex existing
		err := o.kc.Get(ctx, path, &ex)
		if err == nil {
			if _, uid := ex.owner(); uid != eg.Metadata.UID {
				continue
			}
			err = o.kc.Delete(ctx, path, ex.Metadata.UID)
		}
		switch {
		case err == nil:
			o.log.Info("previous configuration deleted, no pod reads it any more", "egress", in.n.ns+"/"+in.n.egress, "configmap", name)
		case kube.IsNotFound(err):
		default:
			left = append(left, name)
			if o.once(in.n, "retire-config/"+name) {
				o.log.Warn("previous configuration not deleted", "egress", in.n.ns+"/"+in.n.egress, "configmap", name, "error", err)
			}
		}
	}
	return left
}
