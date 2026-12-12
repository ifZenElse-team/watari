package controller

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The configuration from the Kubernetes API.
//
// The controller's configuration file is a ConfigMap mounted by the
// kubelet, which refreshes the file with its own period: a change reaches
// the file a minute or more after the ConfigMap was written (measured 60–80
// s). A promotion or a new instance count that seems ignored for a minute
// looks like a failure, so the controller also watches its own ConfigMap
// through the API (list + watch by name, the same client as scaling) and
// applies a new content within seconds. The file stays: it is the start-up
// source (a pod always starts with the file of its generation) and the
// fallback while the API cannot be reached or is not allowed; both go
// through the same parsing, validation and "a refused configuration keeps
// the previous one" rules (Controller.applyLocked), and a content applied
// from one source is not applied again from the other.

// kConfigMap is a ConfigMap (only what is needed).
type kConfigMap struct {
	Metadata kMeta             `json:"metadata"`
	Data     map[string]string `json:"data"`
}

// configSource watches the controller's ConfigMap.
type configSource struct {
	c         *Controller
	ns, name  string
	key       string // the key holding the configuration file
	kube      KubeAPI
	newClient func(KubeAPI) (*kubeClient, error)

	mu        sync.Mutex
	r         *reflector[kConfigMap] // nil until the client is made
	delivered bool                   // the last view of the ConfigMap had the key
}

// serving reports whether the API currently delivers the configuration: the
// ConfigMap with the key was seen, and the watch has been confirmed within
// scaling.kubernetes.stale_after without an error since. While it does, the
// mounted file is not used (it only lags behind).
func (s *configSource) serving() bool {
	s.mu.Lock()
	r, delivered := s.r, s.delivered
	s.mu.Unlock()
	if r == nil || !delivered {
		return false
	}
	_, st := r.snapshot()
	return st.err == nil && st.fresh(s.c.now(), s.kube.StaleAfter.D())
}

// newConfigSource parses ref ("namespace/name" or "name"); the API access
// comes from the start-up configuration's scaling.kubernetes (server,
// credentials, request timeout), else from inside the cluster.
func newConfigSource(c *Controller, ref, key string, cfg *Config) (*configSource, error) {
	k := KubeAPI{RequestTimeout: Duration(10 * time.Second), StaleAfter: Duration(90 * time.Second)}
	if cfg.Scaling != nil {
		k = cfg.Scaling.Kubernetes
	}
	ns, name, found := strings.Cut(ref, "/")
	if !found {
		ns, name = namespaceOf(k), ref
	}
	if !nameRe.MatchString(ns) || !nameRe.MatchString(name) || key == "" || key == "." {
		return nil, i18n.Errorf("ctlconfig.configmap_ref", "ref", ref)
	}
	return &configSource{c: c, ns: ns, name: name, key: key, kube: k, newClient: newKubeClient}, nil
}

// run lists and watches the ConfigMap until ctx is cancelled. A client that
// cannot be made (not inside a cluster, no CA file yet) is tried again with
// a growing pause; API errors are retried by the reflector. Meanwhile the
// file keeps working.
func (s *configSource) run(ctx context.Context) {
	log := s.c.log.With("configmap", s.ns+"/"+s.name)
	var kc *kubeClient
	for pause := kubeClientRetryMin; kc == nil; pause = min(2*pause, kubeClientRetryMax) {
		var err error
		if kc, err = s.newClient(s.kube); err != nil {
			if pause == kubeClientRetryMin {
				log.Warn("configuration from the Kubernetes API unavailable, the mounted file is used", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
		}
	}
	q := url.Values{"fieldSelector": {"metadata.name=" + s.name}}
	r := newReflector[kConfigMap]("configmaps", "/api/v1/namespaces/"+s.ns+"/configmaps", q, kc, s.c.now,
		func(o *kConfigMap) string { return o.Metadata.Name }, func(o *kConfigMap) string { return o.Metadata.ResourceVersion })
	r.watchFor = watchLife(s.kube.StaleAfter.D())
	r.onChange = func() {
		items, _ := r.snapshot()
		var data string
		found := false
		for _, cm := range items {
			if cm.Metadata.Name == s.name {
				data, found = cm.Data[s.key]
			}
		}
		s.mu.Lock()
		was := s.delivered
		s.delivered = found
		s.mu.Unlock()
		if !found {
			if was || len(items) > 0 {
				log.Warn("the ConfigMap is missing or has no configuration key, the mounted file is used", "key", s.key)
			}
			return
		}
		s.c.applyFromAPI([]byte(data))
	}
	r.onErr = func(_ string, err error, first bool) {
		if first {
			log.Warn("configuration from the Kubernetes API unavailable, the mounted file is used", "error", err, "forbidden", isForbidden(err))
		}
	}
	r.onOK = func(string) { log.Info("configuration from the Kubernetes API available again") }
	s.mu.Lock()
	s.r = r
	s.mu.Unlock()
	log.Info("watching the configuration through the Kubernetes API", "key", s.key)
	r.run(ctx)
}
