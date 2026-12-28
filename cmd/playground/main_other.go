//go:build !(js && wasm)

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "playground runs in a browser only: build it with GOOS=js GOARCH=wasm (see web/playground)")
	os.Exit(1)
}
