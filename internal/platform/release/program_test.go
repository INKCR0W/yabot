package release

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnverifiedProgramNeverRuns(t *testing.T) {
	program := []byte("program " + newVersion)
	valid := func() map[string]any {
		return map[string]any{"version": newVersion, "files": platformFiles(program)}
	}
	remove := func(name string) func(*testing.T, *harness) {
		return func(t *testing.T, h *harness) {
			if err := os.Remove(filepath.Join(h.dir, newVersion, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name     string
		version  string
		sabotage func(*testing.T, *harness)
	}{
		{"program changed", newVersion, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+programName, bytes.ToUpper(program))
		}},
		{"program grown", newVersion, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+programName, append(program[:len(program):len(program)], 'x'))
		}},
		{"signed size wrong", newVersion, func(t *testing.T, h *harness) {
			m := valid()
			for _, file := range m["files"].(map[string]any) {
				file.(map[string]any)["size"] = len(program) + 1
			}
			h.sign(t, newVersion, m)
		}},
		{"manifest changed", newVersion, func(t *testing.T, h *harness) {
			path := newVersion + "/" + manifestName
			data, err := os.ReadFile(filepath.Join(h.dir, path))
			if err != nil {
				t.Fatal(err)
			}
			h.writeFile(t, path, append(data, ' '))
		}},
		{"signature changed", newVersion, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+signatureName, make([]byte, ed25519.SignatureSize))
		}},
		{"signature too long", newVersion, func(t *testing.T, h *harness) {
			path := newVersion + "/" + signatureName
			data, err := os.ReadFile(filepath.Join(h.dir, path))
			if err != nil {
				t.Fatal(err)
			}
			h.writeFile(t, path, append(data, 0))
		}},
		{"signature truncated", newVersion, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+signatureName, []byte("short"))
		}},
		{"signed by another key", newVersion, func(t *testing.T, h *harness) {
			h.key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
			h.sign(t, newVersion, valid())
		}},
		{"manifest of another version", newVersion, func(t *testing.T, h *harness) {
			m := valid()
			m["version"] = oldVersion
			h.sign(t, newVersion, m)
		}},
		{"platform missing", newVersion, func(t *testing.T, h *harness) {
			m := valid()
			m["files"] = map[string]any{"plan9/mips": map[string]any{}}
			h.sign(t, newVersion, m)
		}},
		{"manifest too large", newVersion, func(t *testing.T, h *harness) {
			m := valid()
			m["padding"] = strings.Repeat("x", maxManifestBytes)
			h.sign(t, newVersion, m)
		}},
		{"signed manifest not JSON", newVersion, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+manifestName, []byte("{"))
			h.writeFile(t, newVersion+"/"+signatureName, ed25519.Sign(h.key, []byte("{")))
		}},
		{"program missing", newVersion, remove(programName)},
		{"manifest missing", newVersion, remove(manifestName)},
		{"signature missing", newVersion, remove(signatureName)},
		{"not installed", "v9.9.9", nil},
		{"path traversal", "../release/" + newVersion, func(t *testing.T, h *harness) {
			m := valid()
			m["version"] = "../release/" + newVersion
			h.sign(t, newVersion, m)
		}},
		{"prerelease", newVersion + "-rc1", func(t *testing.T, h *harness) { h.install(t, newVersion+"-rc1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.install(t, newVersion)
			if tc.sabotage != nil {
				tc.sabotage(t, h)
			}
			if _, err := h.check(t.Context(), filepath.Join(h.dir, tc.version), tc.version); err == nil {
				t.Error("check succeeded")
			}
			if err := h.execInstalled(t.Context(), tc.version); err == nil {
				t.Error("exec succeeded")
			}
			assertRuns(t, "check", h.checks)
			assertRuns(t, "exec", h.execs)
		})
	}

	t.Run("invalid public key", func(t *testing.T) {
		h := newHarness(t, "")
		h.install(t, newVersion)
		h.deps.PublicKey = nil
		if err := h.execInstalled(t.Context(), newVersion); err == nil {
			t.Error("exec succeeded")
		}
		assertRuns(t, "exec", h.execs)
	})
}

func TestCheckVerifiesDirectoryAgainstVersion(t *testing.T) {
	h := newHarness(t, "")
	h.install(t, newVersion)
	staging := filepath.Join(h.dir, newVersion+".tmp")
	if err := os.Rename(filepath.Join(h.dir, newVersion), staging); err != nil {
		t.Fatal(err)
	}
	if _, err := h.check(t.Context(), staging, newVersion); err != nil {
		t.Errorf("check of a staged release: %v", err)
	}
	if _, err := h.check(t.Context(), staging, oldVersion); err == nil {
		t.Error("check accepted a directory holding another version")
	}
	assertRuns(t, "check", h.checks, programRun{version: newVersion + ".tmp"})
}
