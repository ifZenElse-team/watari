package operator

import (
	"strings"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// Who may reach the proxy: the object's own namespace is always admitted
// unless allowSameNamespace is false, and spec.proxy.networkPolicy.from adds
// to it (it used to replace it: an object with "from" locked out the pods
// next to it).
func TestRenderProxyNetworkPolicyFrom(t *testing.T) {
	const (
		same = `{"podSelector":{}}`
		apps = `{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"apps"}}}`
		ctl  = `{"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"egress","app.kubernetes.io/name":"watari-controller"}}}`
	)
	no, yes := false, true
	for _, c := range []struct {
		name string
		from []v1.Object
		same *bool
		want string
	}{
		{"default", nil, nil, same + "," + ctl},
		{"from adds to the own namespace", []v1.Object{v1.Object(apps)}, nil, same + "," + apps + "," + ctl},
		{"explicit true", []v1.Object{v1.Object(apps)}, &yes, same + "," + apps + "," + ctl},
		{"own namespace off", []v1.Object{v1.Object(apps)}, &no, apps + "," + ctl},
		{"own namespace off, nobody else", nil, &no, ctl},
	} {
		eg := sampleEgress()
		eg.Spec.Proxy.NetworkPolicy.From = c.from
		eg.Spec.Proxy.NetworkPolicy.AllowSameNamespace = c.same
		ingress := renderByName(t, eg)["NetworkPolicy/egress-clients"]["spec"].(obj)["ingress"].([]obj)
		if got := mustJSON(t, ingress[0]); !strings.HasPrefix(got, `{"from":[`+c.want+`],"ports":[{"port":8888,`) {
			t.Errorf("%s: proxy rule\n got %s\nwant from [%s]", c.name, got, c.want)
		}
		// The service port stays with the controller alone.
		if got := mustJSON(t, ingress[1]); !strings.HasPrefix(got, `{"from":[`+ctl+`],`) {
			t.Errorf("%s: service port rule %s", c.name, got)
		}
	}
}
