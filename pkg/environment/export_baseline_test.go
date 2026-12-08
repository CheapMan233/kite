package environment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteBaselineManifest(t *testing.T) {
	dir := t.TempDir()
	if err := writeBaselineManifest(dir); err != nil {
		t.Fatalf("writeBaselineManifest: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "baseline.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["k8s"]; !ok {
		t.Fatalf("missing k8s key: %s", string(b))
	}
	if _, ok := m["exportedAt"]; !ok {
		t.Fatalf("missing exportedAt: %s", string(b))
	}
	t.Logf("baseline.json = %s", string(b))
}
