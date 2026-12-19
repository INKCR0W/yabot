package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	manifestTimeout = 15 * time.Second // Covers the manifest and its signature together.
	programTimeout  = 5 * time.Minute
	maxProgramBytes = 64 << 20
	edgeSource      = "download/edge" // Holds only the newest edge version.
)

// Updater finds and installs published releases. It never affects the running process.
type Updater struct {
	manager *Manager
	baseURL string
	client  *http.Client
}

// NewUpdater fails if the running program has no release version, because it then has no place in the version order.
// baseURL is the releases page of the repository, without a trailing slash.
func NewUpdater(manager *Manager, baseURL string) (*Updater, error) {
	if err := validateVersion(manager.deps.Version); err != nil {
		return nil, err
	}
	return &Updater{manager: manager, baseURL: baseURL, client: &http.Client{}}, nil
}

// Latest returns the newest version published on channel, and whether it is newer than the running one.
func (u *Updater) Latest(ctx context.Context, channel Channel) (version string, newer bool, err error) {
	source := "latest/download"
	if channel == Edge {
		source = edgeSource
	}
	data, signature, err := u.fetchManifest(ctx, source)
	if err != nil {
		return "", false, err
	}
	m, err := openManifest(data, signature, u.manager.deps.PublicKey)
	if err != nil {
		return "", false, err
	}
	newer, err = u.Newer(m.Version)
	if err != nil {
		return "", false, err
	}
	// One key signs both channels.
	if ChannelOf(m.Version) != channel {
		return "", false, fmt.Errorf("the %s channel offers version %q of another channel", channel, m.Version)
	}
	return m.Version, newer, nil
}

// Newer reports whether version is newer than the running one. It fails only if version is invalid.
func (u *Updater) Newer(version string) (bool, error) {
	if err := validateVersion(version); err != nil {
		return false, err
	}
	return compareVersions(version, u.manager.deps.Version) > 0, nil
}

// Install downloads and verifies version, then runs its check. If version is an edge version that is neither
// installed nor published any more, a newer one takes its place. installed is the version that is ready to run,
// and migrates reports whether it would upgrade the database.
// Calls must not overlap: each one deletes the unfinished downloads of all others.
func (u *Updater) Install(ctx context.Context, version string) (installed string, migrates bool, err error) {
	m := u.manager
	if err := validateVersion(version); err != nil {
		return "", false, err
	}
	if err := m.clean(version); err != nil {
		return "", false, fmt.Errorf("clean release directory: %w", err)
	}
	dir := filepath.Join(m.dir, version)
	err = verify(dir, version, m.deps.PublicKey)
	if err == nil {
		migrates, err = m.checkTarget(ctx, dir, version)
		if err != nil {
			return "", false, err
		}
		return version, migrates, nil
	}
	m.deps.Log.Info("downloading release", "release", version, "reason", err)

	source := "download/" + version
	if ChannelOf(version) == Edge {
		source = edgeSource
	}
	data, signature, err := u.fetchManifest(ctx, source)
	if err != nil {
		return "", false, err
	}
	found, err := openManifest(data, signature, m.deps.PublicKey)
	if err != nil {
		return "", false, err
	}
	if ChannelOf(version) == Edge {
		if ChannelOf(found.Version) != Edge || compareVersions(found.Version, version) < 0 {
			return "", false, fmt.Errorf("edge manifest is for version %q, want an edge version not older than %q", found.Version, version)
		}
		version, dir = found.Version, filepath.Join(m.dir, found.Version)
	}
	program, err := downloadable(found, version)
	if err != nil {
		return "", false, err
	}

	if err := os.MkdirAll(m.dir, 0700); err != nil {
		return "", false, fmt.Errorf("create release directory: %w", err)
	}
	staging := dir + stagingSuffix
	if err := os.Mkdir(staging, 0700); err != nil {
		return "", false, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(staging))
		}
	}()
	if err := writeSynced(filepath.Join(staging, manifestName), data); err != nil {
		return "", false, fmt.Errorf("write manifest: %w", err)
	}
	if err := writeSynced(filepath.Join(staging, signatureName), signature); err != nil {
		return "", false, fmt.Errorf("write manifest signature: %w", err)
	}
	if err := u.downloadProgram(ctx, source, program, filepath.Join(staging, programName)); err != nil {
		return "", false, err
	}
	migrates, err = m.checkTarget(ctx, staging, version)
	if err != nil {
		return "", false, err
	}
	if err := m.publish(staging, dir); err != nil {
		return "", false, err
	}
	return version, migrates, nil
}

// publish makes a checked release available under its final name, in place of a damaged one.
func (m *Manager) publish(staging, dir string) error {
	if err := m.syncDir(staging); err != nil {
		return fmt.Errorf("sync staging directory: %w", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove damaged release: %w", err)
	}
	if err := os.Rename(staging, dir); err != nil {
		return fmt.Errorf("publish release: %w", err)
	}
	if err := m.syncDir(m.dir); err != nil {
		return fmt.Errorf("sync release directory: %w", err)
	}
	return nil
}

// clean removes unfinished downloads and the releases that nothing refers to.
func (m *Manager) clean(target string) error {
	entries, err := os.ReadDir(m.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	s, stateErr := m.readState()
	isStateUnknown := stateErr != nil && !errors.Is(stateErr, fs.ErrNotExist)
	if isStateUnknown {
		m.deps.Log.Error("cannot read the release state; keeping every installed release", "error", stateErr)
	}
	var errs []error
	for _, entry := range entries {
		version, isStaging := strings.CutSuffix(entry.Name(), stagingSuffix)
		if !entry.IsDir() || validateVersion(version) != nil {
			continue
		}
		if !isStaging {
			if isStateUnknown {
				continue
			}
			switch version {
			case s.Current, s.Previous, m.deps.Version, target:
				continue
			}
		}
		errs = append(errs, os.RemoveAll(filepath.Join(m.dir, entry.Name())))
	}
	return errors.Join(errs...)
}

// checkTarget runs the check of the release in dir and makes sure that it would replace this process.
func (m *Manager) checkTarget(ctx context.Context, dir, version string) (migrates bool, err error) {
	result, err := m.check(ctx, dir, version)
	if err != nil {
		return false, err
	}
	if result.Version != version {
		return false, fmt.Errorf("release %q reports version %q", version, result.Version)
	}
	got, gotErr := filepath.Abs(result.StoreDir)
	want, wantErr := filepath.Abs(m.deps.StoreDir)
	if err := errors.Join(gotErr, wantErr); err != nil {
		return false, fmt.Errorf("resolve data directory: %w", err)
	}
	// The configuration may have changed since this process started.
	if got != want {
		return false, fmt.Errorf("release %q would use data directory %q, but this process uses %q", version, got, want)
	}
	return result.Migrates, nil
}

func (u *Updater) fetchManifest(ctx context.Context, source string) (data, signature []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, manifestTimeout)
	defer cancel()
	err = u.fetch(ctx, source+"/"+manifestName, func(body io.Reader) (err error) {
		data, err = readAtMost(body, maxManifestBytes)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	err = u.fetch(ctx, source+"/"+signatureName, func(body io.Reader) (err error) {
		signature, err = readAtMost(body, maxSignatureBytes)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return data, signature, nil
}

func (u *Updater) downloadProgram(ctx context.Context, source string, want manifestFile, path string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, programTimeout)
	defer cancel()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return fmt.Errorf("create program: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	err = u.fetch(ctx, source+"/"+want.Name, func(body io.Reader) error { return copyProgram(file, body, want) })
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync program: %w", err)
	}
	return nil
}

func (u *Updater) fetch(ctx context.Context, path string, read func(body io.Reader) error) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("download %s: %w", path, err)
		}
	}()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.baseURL+"/"+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "yabot")
	response, err := u.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	return read(response.Body)
}

// downloadable returns the program for this platform after checking everything that its download relies on.
func downloadable(m manifest, version string) (manifestFile, error) {
	program, err := m.program(version)
	if err != nil {
		return manifestFile{}, err
	}
	if !regexp.MustCompile(`^\w[\w.-]*$`).MatchString(program.Name) {
		return manifestFile{}, fmt.Errorf("invalid program name %q", program.Name)
	}
	if program.Size <= 0 || program.Size > maxProgramBytes {
		return manifestFile{}, fmt.Errorf("program size %d is not between 1 and %d bytes", program.Size, maxProgramBytes)
	}
	return program, nil
}
