package v1alpha1

import (
	"encoding/json"
	"reflect"
	"testing"
)

// All tags parse, and default values fit the field type.
func TestTagsValid(t *testing.T) {
	var walk func(reflect.Type, string)
	seen := map[reflect.Type]bool{}
	walk = func(tp reflect.Type, path string) {
		for tp.Kind() == reflect.Pointer || tp.Kind() == reflect.Slice || tp.Kind() == reflect.Map {
			tp = tp.Elem()
		}
		if tp.Kind() != reflect.Struct || seen[tp] {
			return
		}
		seen[tp] = true
		for i := range tp.NumField() {
			f := tp.Field(i)
			tag, err := ParseTag(f.Tag.Get("egress"))
			if err != nil {
				t.Errorf("%s.%s: %v", path, f.Name, err)
				continue
			}
			if tag.Default != nil {
				ptr := reflect.New(f.Type)
				if err := json.Unmarshal(tag.Default, ptr.Interface()); err != nil {
					t.Errorf("%s.%s: default %s does not fit type %s: %v", path, f.Name, tag.Default, f.Type, err)
				}
			}
			walk(f.Type, path+"."+f.Name)
		}
	}
	walk(reflect.TypeOf(Egress{}), "Egress")
}

func TestDefault(t *testing.T) {
	zero := int32(0)
	s := EgressSpec{Servers: []ServerSpec{{Name: "a"}, {Name: "b", KeySource: "file"}}, Proxy: ProxySpec{SOCKS5Port: &zero}}
	Default(&s)
	if s.Copies.Mode != "fixed" || s.Copies.Count != 3 || s.Copies.Manage == nil || !*s.Copies.Manage {
		t.Fatalf("copies: %+v", s.Copies)
	}
	if s.Servers[0].KeySource != "managed" || s.Servers[1].KeySource != "file" {
		t.Fatalf("keySource: %+v", s.Servers)
	}
	if *s.Proxy.SOCKS5Port != 0 || s.Proxy.HTTPPort != 8888 || len(s.Proxy.ConnectPorts) != 2 {
		t.Fatalf("proxy: %+v", s.Proxy)
	}
	if len(s.Health.Targets) != 2 || s.Rollout.Promote != "manual" || *s.Deletion.ReleaseSlots != true {
		t.Fatalf("health/rollout/deletion: %+v %+v %+v", s.Health, s.Rollout, s.Deletion)
	}
	if s.Peers != nil || s.Notifications.Telegram != nil {
		t.Fatal("optional blocks appeared by themselves")
	}
	if s.Servers[0].Agent != nil {
		t.Fatal("an agent appeared by itself")
	}
	// The join token reference: optional; the key defaults to "token".
	j := EgressSpec{Servers: []ServerSpec{
		{Name: "a", Agent: &AgentSpec{URL: "https://a.example.com:7443"}},
		{Name: "b", Agent: &AgentSpec{URL: "https://b.example.com:7443", JoinTokenSecretRef: &JoinTokenSecretRef{Name: "join"}}},
		{Name: "c", Agent: &AgentSpec{URL: "https://c.example.com:7443", JoinTokenSecretRef: &JoinTokenSecretRef{Name: "join", Key: "c"}}},
	}}
	Default(&j)
	if j.Servers[0].Agent.JoinTokenSecretRef != nil || j.Servers[1].Agent.JoinTokenSecretRef.Key != "token" || j.Servers[2].Agent.JoinTokenSecretRef.Key != "c" {
		t.Fatalf("joinTokenSecretRef: %+v %+v %+v", j.Servers[0].Agent, j.Servers[1].Agent.JoinTokenSecretRef, j.Servers[2].Agent.JoinTokenSecretRef)
	}
}
