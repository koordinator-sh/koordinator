package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClusterColocationProfileSpecQoSClassOmitEmpty(t *testing.T) {
	spec := ClusterColocationProfileSpec{}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(raw), `"qosClass"`) {
		t.Fatalf("expected unset optional qosClass to be omitted from JSON, got %s", string(raw))
	}

	setSpec := ClusterColocationProfileSpec{QoSClass: "LS"}
	rawSet, err := json.Marshal(setSpec)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if !strings.Contains(string(rawSet), `"qosClass":"LS"`) {
		t.Fatalf("expected set qosClass to be serialized, got %s", string(rawSet))
	}
}
