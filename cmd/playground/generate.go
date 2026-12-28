// Command playground is the generator behind the web playground
// (web/playground): the TypeScript backend compiled to WebAssembly. A schema goes
// in as text and the generated module comes back as text; no file is read or
// written.
package main

import (
	"encoding/json"
	"fmt"

	_ "github.com/sofa-buffers/generator/generators/typescript"
	"github.com/sofa-buffers/generator/internal/parser"
	"github.com/sofa-buffers/generator/internal/pipeline"
)

// schemaName is what error messages call the schema text.
const schemaName = "schema"

// result is what the page receives, as JSON: Error, or the two others.
type result struct {
	Error string `json:"error,omitempty"`
	// IR is the schema as sofabgen --dump-ir prints it.
	IR json.RawMessage `json:"ir,omitempty"`
	// Code is the generated TypeScript module.
	Code string `json:"code,omitempty"`
}

// generate compiles one schema (YAML or JSON) and returns a result as JSON.
func generate(schema string) (out string) {
	defer func() {
		// A panic would end the WebAssembly instance and with it the page.
		if r := recover(); r != nil {
			out = encode(result{Error: fmt.Sprintf("internal error: %v", r)})
		}
	}()
	res, err := run(schema)
	if err != nil {
		return encode(result{Error: err.Error()})
	}
	return encode(res)
}

func run(schema string) (result, error) {
	doc, err := parser.Parse([]byte(schema), schemaName)
	if err != nil {
		return result{}, err
	}
	res, err := pipeline.RunDocument(doc, pipeline.Options{DefPath: schemaName, Lang: "typescript"})
	if err != nil {
		return result{}, err
	}
	if len(res.Files) != 1 {
		return result{}, fmt.Errorf("expected one generated file, got %d", len(res.Files))
	}
	return result{IR: res.Schema.Dump(), Code: string(res.Files[0].Content)}, nil
}

func encode(r result) string {
	b, err := json.Marshal(r)
	if err != nil {
		return `{"error":"internal error: result is not valid JSON"}`
	}
	return string(b)
}
