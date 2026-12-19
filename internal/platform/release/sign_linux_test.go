//go:build linux

package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSignRelease(t *testing.T) {
	for _, tool := range []string{"bash", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("signing requires %s: %v", tool, err)
		}
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	other, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, version, key string
		public             ed25519.PublicKey
		missing, success   bool
	}{
		{"stable", "v12.3.45", key, public, false, true},
		{"wrong public key", newVersion, key, other, false, false},
		{"prerelease", "v1.2.3-rc.1", key, public, false, false},
		{"build metadata", "v1.2.3+build", key, public, false, false},
		{"short version", "v1.2", key, public, false, false},
		{"missing prefix", "1.2.3", key, public, false, false},
		{"empty key", newVersion, "", public, false, false},
		{"missing program", newVersion, key, public, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dest := filepath.Join(root, "release")
			source := filepath.Join(root, "release.go")
			declaration := "const releasePublicKey = \"" + base64.StdEncoding.EncodeToString(tc.public) + "\"\n"
			if err := os.WriteFile(source, []byte(declaration), 0600); err != nil {
				t.Fatal(err)
			}
			for _, arch := range []string{"amd64", "arm64"} {
				if tc.missing && arch == "arm64" {
					continue
				}
				dir := filepath.Join(root, "linux_"+arch)
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, programName), []byte(arch), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "../../../deploy/sign-release.sh", tc.version, root, dest)
			cmd.Env = append(os.Environ(), "YABOT_RELEASE_KEY="+tc.key, "YABOT_RELEASE_PUBLIC_KEY_FILE="+source)
			output, err := cmd.CombinedOutput()
			if bytes.Contains(output, []byte(base64.StdEncoding.EncodeToString(der)[:32])) {
				t.Fatal("private key in script output")
			}
			if !tc.success {
				if err == nil {
					t.Fatal("signing unexpectedly succeeded")
				}
				if _, err := os.Stat(filepath.Join(dest, signatureName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected no signature, stat error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("signing failed: %v: %s", err, output)
			}
			checkSignedAssets(t, dest, tc.version, public)
		})
	}
}

func checkSignedAssets(t *testing.T, dir, version string, public ed25519.PublicKey) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Files map[string]struct {
			Name string
			manifestFile
		}
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 2 {
		t.Fatalf("unexpected files: %v", m.Files)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		entry := m.Files["linux/"+arch]
		if entry.Name != "yabot-linux-"+arch {
			t.Fatalf("unexpected name for %s: %q", arch, entry.Name)
		}
		path := filepath.Join(dir, entry.Name)
		program, err := os.ReadFile(path)
		if err != nil || string(program) != arch {
			t.Fatalf("program for %s = %q, %v", arch, program, err)
		}
		if err := verifyFile(path, entry.manifestFile); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("no release binary for this architecture")
	}
	if err := os.Rename(filepath.Join(dir, "yabot-linux-"+runtime.GOARCH), filepath.Join(dir, programName)); err != nil {
		t.Fatal(err)
	}
	if err := verify(dir, version, public); err != nil {
		t.Fatal(err)
	}
}
