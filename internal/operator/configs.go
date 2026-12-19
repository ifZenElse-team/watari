package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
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
// (previousConfigs, retireConfigs). The operator cannot read pods (its RBAC
// has no pods); it judges by the status of the Deployment and the
// StatefulSet, for the instances (which may be DaemonSet pods, managed by the
// controller) by the controller's rollout report, and in every case by the
// pods themselves as the controller lists them (it may list the pods of its
// namespace): the ConfigMaps that the instance and controller pods mount,
// any phase, terminating pods included (unmounted). A ConfigMap a listed pod
// still mounts stays, and so does every one while the controller does not
// report the lists (it has just started and has not read them yet, or it is
// older than 1.9.2): the rollout report of a controller that has not read the
// pods yet counts every instance as being on the current template, and a
// Deployment does not count its terminating pods.

// configGeneration identifies the build of the operator that renders the
// configurations: 10 hex characters of the hash of its image and version.
// The image is the canonical one (canonicalImage), so one build under one
// digest is one generation whatever tag it was started with.
func configGeneration(image, version string) string {
	sum := sha256.Sum256([]byte(image + "\x00" + version))
	return hex.EncodeToString(sum[:])[:10]
}

// canonicalImage is the operator image as the operator writes it into the
// pod templates and hashes it into the configuration generation: where the
// reference has a digest, its tag is the build version of the operator.
//
// The digest is what runs (a reference with a digest is pulled by the
// digest; the tag is only a name then), and the operator knows its own
// build. With GitOps the tag and the digest change separately: Flux applies
// new values (image.digest) before it has fetched the new chart, so the new
// build runs for a few seconds as "<repo>:<previous tag>@<new digest>", and
// then the new chart restarts it as "<repo>:<new tag>@<new digest>". Both
// pods are the same build, but they rendered two configuration generations
// and two pod templates, so the controller Deployment and the instances
// were changed twice within seconds (#67). With the tag taken from the
// build, both render the same.
//
// Without a digest the tag is what is pulled and stays as it is; so does a
// build without a version ("dev", a local build) or one whose version is not
// a valid tag.
func canonicalImage(image, version string) string {
	repo, tag, digest := splitImage(image)
	if digest == "" || tag == version || version == "dev" || !imageTagRe.MatchString(version) {
		return image
	}
	return imageRef(repo, version, digest)
}

// imageTagRe is a valid image tag (the OCI distribution grammar).
var imageTagRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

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

// generationRe is the generation suffix of a configuration name
// (configGeneration).
var generationRe = regexp.MustCompile(`^[0-9a-f]{10}$`)

// liveControllerConfig is the ConfigMap the controller pod template mounts
// when its name is one of this Egress's controller configurations
// (<egress>-controller-config, of any generation); "" otherwise. The
// operator writes into it on deletion and reads the applied servers from it,
// so a volume edited to name another ConfigMap is not followed (whose it
// is, is checked by the owner before any write: writeDecommission).
func liveControllerConfig(n names, template json.RawMessage) string {
	name, base := configVolume(template), n.controllerConfig()
	if name == base {
		return name
	}
	if gen, ok := strings.CutPrefix(name, base+"-"); ok && generationRe.MatchString(gen) {
		return name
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

// unmounted splits the previous ConfigMaps of the instances (controllers:
// false) or of the controller into those that no pod mounts by the
// controller's pod lists (free) and those that a pod still mounts (mounted).
// known is false while the lists are not reported (an older controller, one
// that has just started, a list that is stale): then nothing is free.
func unmounted(rep *engineReport, controllers bool, list []string) (free, mounted []string, known bool) {
	if rep == nil || rep.Scaling.ConfigMounts == nil {
		return nil, nil, false
	}
	cm := rep.Scaling.ConfigMounts
	known, in := cm.InstancesKnown, cm.Instances
	if controllers {
		known, in = cm.ControllersKnown, cm.Controllers
	}
	if !known {
		return nil, nil, false
	}
	for _, name := range list {
		if slices.Contains(in, name) {
			mounted = append(mounted, name)
		} else {
			free = append(free, name)
		}
	}
	return free, mounted, true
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
