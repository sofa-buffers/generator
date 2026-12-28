package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sofa-buffers/generator/internal/config"
	"github.com/sofa-buffers/generator/internal/pipeline"
)

func call(t *testing.T, schema string) result {
	t.Helper()
	var r result
	if err := json.Unmarshal([]byte(generate(schema)), &r); err != nil {
		t.Fatalf("generate returned no JSON: %v", err)
	}
	return r
}

// The playground must show what sofabgen writes, for every example it offers.
func TestGenerateMatchesThePipeline(t *testing.T) {
	files, err := filepath.Glob("../../web/playground/examples/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no playground examples found: %v", err)
	}
	for _, file := range append(files, "../../examples/messages/example.yaml") {
		t.Run(filepath.Base(file), func(t *testing.T) {
			text, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			got := call(t, string(text))
			if got.Error != "" {
				t.Fatal(got.Error)
			}
			want, err := pipeline.Run(pipeline.Options{DefPath: file, Lang: "typescript", Config: config.Empty()})
			if err != nil {
				t.Fatal(err)
			}
			if got.Code != string(want.Files[0].Content) {
				t.Error("code differs from what the pipeline generates for the file")
			}
			if !json.Valid(got.IR) {
				t.Error("IR is not valid JSON")
			}
		})
	}
}

func TestGenerateReportsErrors(t *testing.T) {
	for name, c := range map[string]struct{ schema, want string }{
		"empty":        {"", "mapping"},
		"not YAML":     {"a: [", "schema"},
		"unknown type": {"version: 1\nmessages:\n  m:\n    payload:\n      a: {id: 0, type: u33}\n", "u33"},
		"other file":   {"version: 1\nmessages:\n  m:\n    payload:\n      a: {id: 0, type: struct, fields: {$ref: 'other.yaml#/$defs/struct/A'}}\n", "other.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			got := call(t, c.schema)
			if !strings.Contains(got.Error, c.want) || got.Code != "" {
				t.Fatalf("error = %q, want one that mentions %q", got.Error, c.want)
			}
		})
	}
}
