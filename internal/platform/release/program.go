package release

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
)

const (
	programName       = "yabot"
	manifestName      = "manifest.json"
	signatureName     = "manifest.json.sig"
	stagingSuffix     = ".tmp"
	maxManifestBytes  = 64 << 10
	maxSignatureBytes = ed25519.SignatureSize
)

// manifest is a stable format: other yabot versions read it, so only ignorable fields may be added.
type manifest struct {
	Version string                  `json:"version"`
	Files   map[string]manifestFile `json:"files"` // Keyed by GOOS/GOARCH.
}

type manifestFile struct {
	Name   string `json:"name"` // Name of the published file.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // Lowercase hex.
}

// CheckResult is what a program prints for -check. Other yabot versions parse it, so fields may only be added.
type CheckResult struct {
	Version  string `json:"version"`
	StoreDir string `json:"store_dir"` // Absolute path.
	Migrates bool   `json:"migrates"`
}

func validateVersion(version string) error {
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(version) {
		return fmt.Errorf("invalid release version %q", version)
	}
	return nil
}

// runVerified is the only way to execute an installed program.
func (m *Manager) runVerified(dir, version string, run func(path string) error) error {
	if err := verify(dir, version, m.deps.PublicKey); err != nil {
		return fmt.Errorf("verify program: %w", err)
	}
	return run(filepath.Join(dir, programName))
}

func verify(dir, version string, key ed25519.PublicKey) error {
	if err := validateVersion(version); err != nil {
		return err
	}
	data, err := readLimited(filepath.Join(dir, manifestName), maxManifestBytes)
	if err != nil {
		return err
	}
	signature, err := readLimited(filepath.Join(dir, signatureName), maxSignatureBytes)
	if err != nil {
		return err
	}
	m, err := openManifest(data, signature, key)
	if err != nil {
		return err
	}
	want, err := m.program(version)
	if err != nil {
		return err
	}
	return verifyFile(filepath.Join(dir, programName), want)
}

// openManifest parses a manifest only after its signature has been verified.
func openManifest(data, signature []byte, key ed25519.PublicKey) (manifest, error) {
	if len(key) != ed25519.PublicKeySize {
		return manifest{}, errors.New("invalid release public key")
	}
	if !ed25519.Verify(key, data, signature) {
		return manifest{}, errors.New("manifest signature does not match")
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	return m, nil
}

// program returns the entry for this platform if the manifest belongs to version.
func (m manifest) program(version string) (manifestFile, error) {
	if m.Version != version {
		return manifestFile{}, fmt.Errorf("manifest is for version %q, want %q", m.Version, version)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	file, ok := m.Files[platform]
	if !ok {
		return manifestFile{}, fmt.Errorf("manifest has no program for %s", platform)
	}
	return file, nil
}

func verifyFile(path string, want manifestFile) (err error) {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return copyProgram(io.Discard, file, want)
}

// copyProgram fails unless src holds exactly the wanted program. It never writes more than want.Size bytes.
func copyProgram(dst io.Writer, src io.Reader, want manifestFile) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, want.Size))
	if err != nil {
		return fmt.Errorf("copy program: %w", err)
	}
	if n != want.Size {
		return fmt.Errorf("program has %d bytes, want %d", n, want.Size)
	}
	if _, err := io.ReadFull(src, make([]byte, 1)); err == nil {
		return fmt.Errorf("program is larger than %d bytes", want.Size)
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("read end of program: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != want.SHA256 {
		return errors.New("program hash does not match")
	}
	return nil
}

func readLimited(path string, limit int64) (data []byte, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err = readAtMost(file, limit)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return data, nil
}

func readAtMost(src io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("content is larger than %d bytes", limit)
	}
	return data, nil
}

// check asks the program in dir whether it can start with the current configuration and database.
func (m *Manager) check(ctx context.Context, dir, version string) (CheckResult, error) {
	var result CheckResult
	err := m.runVerified(dir, version, func(path string) error {
		ctx, cancel := context.WithTimeout(ctx, m.checkTimeout)
		defer cancel()
		stdout, err := m.runProgram(ctx, path, []string{"-config", m.deps.ConfigPath, "-check"}, programEnv())
		if err != nil {
			return err
		}
		if err := json.Unmarshal(stdout, &result); err != nil {
			return fmt.Errorf("parse check result: %w", err)
		}
		return nil
	})
	if err != nil {
		return CheckResult{}, fmt.Errorf("check release %q: %w", version, err)
	}
	return result, nil
}

func runProgram(ctx context.Context, path string, args, env []string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		return nil, fmt.Errorf("%w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}
