//go:build js && wasm

package main

import "syscall/js"

// main installs sofabgenGenerate(schema string) string and stays alive to serve it.
func main() {
	js.Global().Set("sofabgenGenerate", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) != 1 || args[0].Type() != js.TypeString {
			return encode(result{Error: "sofabgenGenerate takes the schema text"})
		}
		return generate(args[0].String())
	}))
	select {}
}
