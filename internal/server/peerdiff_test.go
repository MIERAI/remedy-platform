package server

import "testing"

// Off (no section, or enabled false): no provider, no stage. On: needs kube_state; namespaces are checked.
func TestPeerDiffSwitch(t *testing.T) {
	ks := &KubeStateConfig{Kubeconfig: "kc"}
	for _, c := range []*Config{{}, {KubeState: ks}, {KubeState: ks, PeerDiff: &PeerDiffConfig{}}} {
		if c.peerDiffProvider(nil) != nil || c.peerDiffStage() != nil || c.checkPeerDiff() != nil {
			t.Errorf("off wired something: %+v", c)
		}
	}
	on := &Config{KubeState: ks, PeerDiff: &PeerDiffConfig{Enabled: true, Namespaces: []string{"lane-b"}}}
	if err := on.checkPeerDiff(); err != nil {
		t.Fatal(err)
	}
	if p := on.peerDiffProvider(nil); p == nil || len(p.Namespaces) != 1 || on.peerDiffStage() == nil || len(on.modelFreeStages()) != 1 {
		t.Errorf("on: %+v", p)
	}
	for _, bad := range []*Config{
		{PeerDiff: &PeerDiffConfig{Enabled: true}},
		{KubeState: ks, PeerDiff: &PeerDiffConfig{Enabled: true, Namespaces: []string{"Bad_NS"}}},
		{KubeState: ks, PeerDiff: &PeerDiffConfig{Enabled: true, Namespaces: []string{"a", "b", "c", "d"}}},
	} {
		if bad.checkPeerDiff() == nil {
			t.Errorf("accepted %+v", bad.PeerDiff)
		}
	}
}
