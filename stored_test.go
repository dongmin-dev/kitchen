package main

import (
	"path/filepath"
	"testing"
)

func TestStoredRecordsKeepTheirShape(t *testing.T) {
	records := map[string]any{
		"run": &Run{}, "panel": &Panel{}, "decisions": &[]Decision{}, "figma": &Design{},
		"build": &buildRecord{}, "simulator": &Device{}, "session": &ChefSession{}, "request": &Request{}, "checks": &[]Report{},
	}
	for name, record := range records {
		stored := read(t, filepath.Join("testdata", "stored", name+".json"))
		must(t, decodeStrict([]byte(stored), record))
		rewritten := filepath.Join(t.TempDir(), name+".json")
		must(t, saveJSON(rewritten, record))
		if read(t, rewritten) != stored {
			t.Fatalf("%s changed shape:\n%s", name, read(t, rewritten))
		}
	}
}
