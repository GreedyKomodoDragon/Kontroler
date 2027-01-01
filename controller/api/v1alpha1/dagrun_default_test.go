package v1alpha1

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestDagRunDefaultParameters(t *testing.T) {
	for _, parameters := range [][]ParameterSpec{nil, {}, {{Name: "token", FromSecret: "task-secret"}}} {
		expected := append([]ParameterSpec{}, parameters...)
		run := &DagRun{Spec: DagRunSpec{DagName: "smoke", Parameters: parameters}}
		if err := (&DagRun{}).Default(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		if run.Spec.Parameters == nil {
			t.Fatal("default parameters must encode as an array rather than null")
		}
		if !reflect.DeepEqual(run.Spec.Parameters, expected) {
			t.Fatal("default changed supplied parameters")
		}
		encoded, err := json.Marshal(run.Spec)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if len(parameters) == 0 && string(fields["parameters"]) != "[]" {
			t.Fatalf("empty parameters encoded as %s", fields["parameters"])
		}
	}
}
