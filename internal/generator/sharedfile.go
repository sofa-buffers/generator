package generator

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SharedFile is implemented by a backend that writes the types several messages
// use into one file with a fixed name, included by the message files. The name
// says nothing about the schema, so a second schema generated into the same
// folder would replace the file and leave the first one's messages with types
// that are gone, or that mean something else. The CLI refuses that
// (CheckSharedFile).
type SharedFile interface {
	// SharedFile is the file's base name, as an include names it.
	SharedFile() string
}

// CheckSharedFile fails when files would replace the shared file named name while
// outDir holds a generated file that includes it and is not one of files.
func CheckSharedFile(name string, files []File, outDir string) error {
	own := map[string]bool{}
	dir, writes := "", false
	for _, f := range files {
		own[filepath.Join(outDir, f.Path)] = true
		if filepath.Base(f.Path) == name {
			dir, writes = filepath.Join(outDir, filepath.Dir(f.Path)), true
		}
	}
	if !writes {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	include := []byte(`#include "` + name + `"`)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for _, e := range entries {
		full := filepath.Join(dir, e.Name())
		if own[full] || !e.Type().IsRegular() || strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())) == stem {
			continue
		}
		switch filepath.Ext(e.Name()) {
		case ".h", ".hpp", ".c":
		default:
			continue
		}
		b, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		// The banner's tool name is configurable (tool_banner), this part is not.
		if bytes.Contains(b, []byte("DO NOT EDIT")) && bytes.Contains(b, include) {
			return fmt.Errorf("%s uses %s but is not part of this schema, and this run would replace %s: "+
				"generate both schemas in one run (--in <dir>) or into separate folders, "+
				"or delete %s if its message no longer exists", full, name, name, full)
		}
	}
	return nil
}
