package livecfg

import "testing"

func TestNormalizeModelImageInput(t *testing.T) {
	got := NormalizeModelImageInput(map[string]bool{
		"cn:glm-5.2": false,
		"gpt-5.2":    true,
		"  ":         false,
	})
	if got == nil {
		t.Fatal("got nil, want non-nil")
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 (%v)", len(got), got)
	}
	if v, ok := got["cn:glm-5.2"]; !ok || v {
		t.Fatalf(`got["cn:glm-5.2"] = %v,%v; want false,true`, v, ok)
	}
	// 裸名两域同时生效
	for _, k := range []string{"cn:gpt-5.2", "global:gpt-5.2"} {
		if v, ok := got[k]; !ok || !v {
			t.Fatalf(`got[%q] = %v,%v; want true,true`, k, v, ok)
		}
	}
	if NormalizeModelImageInput(nil) != nil {
		t.Fatal("nil in → want nil out")
	}
	if NormalizeModelImageInput(map[string]bool{"": true}) != nil {
		t.Fatal("blank key only → want nil out")
	}
}

func TestSnapshotImageInputFor(t *testing.T) {
	var zero Snapshot
	if _, ok := zero.ImageInputFor("cn", "glm-5.2"); ok {
		t.Fatal("zero snapshot must not override")
	}
	s := Snapshot{ModelImageInput: NormalizeModelImageInput(map[string]bool{
		"cn:glm-5.2": false,
		"gpt-5.2":    true,
	})}
	if v, ok := s.ImageInputFor("cn", "glm-5.2"); !ok || v {
		t.Fatalf("cn:glm-5.2 = %v,%v; want false,true", v, ok)
	}
	// 只写了 cn: 的条目不能泄漏到 global
	if _, ok := s.ImageInputFor("global", "glm-5.2"); ok {
		t.Fatal("cn-only entry must not override global")
	}
	if v, ok := s.ImageInputFor("global", "gpt-5.2"); !ok || !v {
		t.Fatalf("global:gpt-5.2 = %v,%v; want true,true", v, ok)
	}
	// 空模型名不匹配任何键
	if _, ok := s.ImageInputFor("cn", ""); ok {
		t.Fatal("empty bare must not override")
	}
}
