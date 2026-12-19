package release

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// updateHarness serves published files and answers checks as the real program would.
type updateHarness struct {
	*harness
	updater     *Updater
	files       map[string][]byte           // Keyed by the path below the releases page.
	handlers    map[string]http.HandlerFunc // Take precedence over files.
	checkResult CheckResult

	mu       sync.Mutex // Guards files and requests.
	requests []string
}

func newUpdateHarness(t *testing.T, runningRelease string) *updateHarness {
	t.Helper()
	h := &updateHarness{
		harness: newHarness(t, runningRelease), files: map[string][]byte{}, handlers: map[string]http.HandlerFunc{},
	}
	dir, err := filepath.Abs(h.deps.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	h.checkResult = CheckResult{Version: newVersion, StoreDir: dir, Migrates: true}
	h.runProgram = func(_ context.Context, path string, args, env []string) ([]byte, error) {
		h.checks = append(h.checks, recordRun(path, args, env))
		if h.checkErr != nil {
			return nil, h.checkErr
		}
		return json.Marshal(h.checkResult)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	h.updater, err = NewUpdater(h.Manager, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *updateHarness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	h.mu.Lock()
	h.requests = append(h.requests, path)
	data, ok := h.files[path]
	h.mu.Unlock()
	if handle, ok := h.handlers[path]; ok {
		handle(w, r)
		return
	}
	if !ok {
		http.Error(w, "secret response body", http.StatusNotFound)
		return
	}
	_, _ = w.Write(data)
}

func (h *updateHarness) assertRequests(t *testing.T, want ...string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Equal(h.requests, want) {
		t.Errorf("requests = %q, want %q", h.requests, want)
	}
}

// publishManifest signs a manifest and serves it at source, a path below the releases page.
func (h *updateHarness) publishManifest(t *testing.T, source string, manifest map[string]any) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[source+"/"+manifestName] = data
	h.files[source+"/"+signatureName] = ed25519.Sign(h.key, data)
}

func releaseProgram(version string) []byte { return []byte("published program " + version) }

func sourceOf(version string) string {
	if ChannelOf(version) == Edge {
		return "download/edge"
	}
	return "download/" + version
}

func (h *updateHarness) publishRelease(t *testing.T, version string, change func(manifest, entry map[string]any)) {
	t.Helper()
	program := releaseProgram(version)
	files := platformFiles(program)
	manifest := map[string]any{"version": version, "files": files}
	if change != nil {
		change(manifest, files[runtime.GOOS+"/"+runtime.GOARCH].(map[string]any))
	}
	h.publishManifest(t, sourceOf(version), manifest)
	h.files[sourceOf(version)+"/asset"] = program
}

// tree maps every path in the release directory to its content. Directories end in a slash.
func (h *updateHarness) tree(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(h.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == h.dir {
			return err
		}
		name, err := filepath.Rel(h.dir, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if entry.IsDir() {
			got[name+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(path)
		got[name] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (h *updateHarness) assertTree(t *testing.T, want map[string]string) {
	t.Helper()
	if got := h.tree(t); !maps.Equal(got, want) {
		t.Errorf("release directory = %q, want %q", got, want)
	}
}

// installed returns before with the published release added.
func (h *updateHarness) installed(before map[string]string, version string) map[string]string {
	want := maps.Clone(before)
	want[version+"/"] = ""
	want[version+"/"+programName] = string(releaseProgram(version))
	for _, name := range []string{manifestName, signatureName} {
		want[version+"/"+name] = string(h.files[sourceOf(version)+"/"+name])
	}
	return want
}

func TestUpdaterUsesDefaultTransport(t *testing.T) {
	// Any other transport has to be configured to honor HTTPS_PROXY.
	if h := newUpdateHarness(t, ""); h.updater.client.Transport != nil {
		t.Errorf("transport = %T, want the default", h.updater.client.Transport)
	}
}

func TestLatest(t *testing.T) {
	for _, tc := range []struct {
		version string
		newer   bool
	}{{"v1.0.10", true}, {"v1.0.9", false}, {"v1.0.8", false}, {"v1.0." + strings.Repeat("9", 50), true}} {
		t.Run(tc.version, func(t *testing.T) {
			h := newUpdateHarness(t, "v1.0.9")
			h.publishManifest(t, "latest/download", map[string]any{"version": tc.version})
			h.handlers["latest/download/"+signatureName] = func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/assets/signature", http.StatusFound)
			}
			h.handlers["assets/signature"] = func(w http.ResponseWriter, r *http.Request) {
				if got := r.UserAgent(); got != "yabot" {
					t.Errorf("user agent = %q, want yabot", got)
				}
				_, _ = w.Write(h.files["latest/download/"+signatureName])
			}
			version, newer, err := h.updater.Latest(t.Context(), Stable)
			if err != nil || version != tc.version || newer != tc.newer {
				t.Errorf("Latest = %q, %t, %v, want %q, %t", version, newer, err, tc.version, tc.newer)
			}
		})
	}
}

func TestLatestFollowsChannel(t *testing.T) {
	const stable, edge = "v1.0.9", "v1.0.10-edge.4"
	for _, tc := range []struct {
		running, want string
		channel       Channel
		isNewer       bool
	}{
		{"v1.0.8", stable, Stable, true},
		{"v1.0.8", edge, Edge, true},
		{"v1.0.10-edge.3", edge, Edge, true},
		{"v1.0.10-edge.3", stable, Stable, false},
		{"v1.0.10", edge, Edge, false},
	} {
		t.Run(tc.running+" on "+string(tc.channel), func(t *testing.T) {
			h := newUpdateHarness(t, tc.running)
			h.publishManifest(t, "latest/download", map[string]any{"version": stable})
			h.publishManifest(t, "download/edge", map[string]any{"version": edge})
			version, newer, err := h.updater.Latest(t.Context(), tc.channel)
			if err != nil || version != tc.want || newer != tc.isNewer {
				t.Errorf("Latest = %q, %t, %v, want %q, %t", version, newer, err, tc.want, tc.isNewer)
			}
		})
	}
}

func TestLatestRefusesOtherChannel(t *testing.T) {
	for _, tc := range []struct {
		channel         Channel
		source, version string
	}{
		{Stable, "latest/download", "v1.0.10-edge.4"},
		{Edge, "download/edge", "v1.0.10"},
	} {
		h := newUpdateHarness(t, "v1.0.8")
		h.publishManifest(t, tc.source, map[string]any{"version": tc.version})
		if version, _, err := h.updater.Latest(t.Context(), tc.channel); err == nil {
			t.Errorf("the %s channel offered %s", tc.channel, version)
		}
	}
}

func TestLatestFailures(t *testing.T) {
	const manifestPath, signaturePath = "latest/download/" + manifestName, "latest/download/" + signatureName
	for _, tc := range []struct {
		name, wantErr string
		sabotage      func(*testing.T, *updateHarness)
	}{
		{"wrong signature", "signature", func(_ *testing.T, h *updateHarness) {
			h.files[signaturePath] = make([]byte, ed25519.SignatureSize)
		}},
		// Parsing before verification would report a different error.
		{"unsigned garbage", "signature does not match", func(_ *testing.T, h *updateHarness) {
			h.files[manifestPath] = []byte("{")
		}},
		{"signature too short", "signature does not match", func(_ *testing.T, h *updateHarness) {
			h.files[signaturePath] = h.files[signaturePath][:63]
		}},
		{"signature too long", "larger than 64 bytes", func(_ *testing.T, h *updateHarness) {
			h.files[signaturePath] = append(h.files[signaturePath], 0)
		}},
		{"manifest too large", "larger than 65536 bytes", func(t *testing.T, h *updateHarness) {
			h.publishManifest(t, "latest/download", map[string]any{
				"version": newVersion, "padding": strings.Repeat("x", maxManifestBytes),
			})
		}},
		{"manifest missing", "404", func(_ *testing.T, h *updateHarness) { delete(h.files, manifestPath) }},
		{"signature missing", "404", func(_ *testing.T, h *updateHarness) { delete(h.files, signaturePath) }},
		{"signed invalid version", "invalid release version", func(t *testing.T, h *updateHarness) {
			h.publishManifest(t, "latest/download", map[string]any{"version": "v1.0.5-rc1"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "")
			h.publishManifest(t, "latest/download", map[string]any{"version": newVersion})
			tc.sabotage(t, h)
			version, newer, err := h.updater.Latest(t.Context(), Stable)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "secret") {
				t.Errorf("error = %v, want one about %q without the response body", err, tc.wantErr)
			}
			if version != "" || newer {
				t.Errorf("Latest = %q, %t with an error", version, newer)
			}
		})
	}
}

func TestInstall(t *testing.T) {
	h := newUpdateHarness(t, oldVersion)
	h.install(t, oldVersion)
	h.putState(t, stateJSON(imageVersion, oldVersion, "", false))
	before := h.tree(t)
	h.publishRelease(t, newVersion, nil)
	var synced []string
	h.syncDir = func(path string) error { synced = append(synced, filepath.Base(path)); return nil }

	installed, migrates, err := h.updater.Install(t.Context(), newVersion)
	if err != nil || installed != newVersion || !migrates {
		t.Fatalf("Install = %q, %t, %v, want %q, true", installed, migrates, err, newVersion)
	}
	h.assertTree(t, h.installed(before, newVersion))
	assertRuns(t, "check", h.checks, programRun{version: newVersion + ".tmp"})
	assertRuns(t, "exec", h.execs)
	if want := []string{newVersion + ".tmp", "release"}; !slices.Equal(synced, want) {
		t.Errorf("synced directories = %q, want %q", synced, want)
	}
	source := "download/" + newVersion + "/"
	h.assertRequests(t, source+manifestName, source+signatureName, source+"asset")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(h.dir, newVersion, programName))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0700 {
			t.Errorf("program mode = %v, want 0700", info.Mode())
		}
	}
}

func TestInstallEdge(t *testing.T) {
	const requested, next = "v1.0.5-edge.9", "v1.0.5-edge.10"
	for _, tc := range []struct {
		name, onDisk, published string
		want, wantErr           string
	}{
		{"still published", "", requested, requested, ""},
		{"replaced by a newer one", "", next, next, ""},
		{"replaced after the next release", "", "v1.0.6-edge.1", "v1.0.6-edge.1", ""},
		{"already downloaded", requested, next, requested, ""},
		{"older one published", "", "v1.0.5-edge.8", "", "not older than"},
		{"stable version published as edge", "", "v1.0.5", "", "edge version"},
		{"invalid version published as edge", "", "../v1.0.5-edge.10", "", "edge version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "")
			if tc.onDisk != "" {
				h.install(t, tc.onDisk)
			}
			before := h.tree(t)
			h.publishRelease(t, next, func(manifest, _ map[string]any) { manifest["version"] = tc.published })
			h.checkResult.Version = tc.want
			installed, migrates, err := h.updater.Install(t.Context(), requested)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Install = %v, want an error about %q", err, tc.wantErr)
				}
				h.assertTree(t, before)
				return
			}
			if err != nil || installed != tc.want || !migrates {
				t.Fatalf("Install = %q, %t, %v, want %q, true", installed, migrates, err, tc.want)
			}
			if err := verify(filepath.Join(h.dir, installed), installed, h.deps.PublicKey); err != nil {
				t.Errorf("installed program: %v", err)
			}
		})
	}
}

func TestInstallCreatesReleaseDirectory(t *testing.T) {
	h := newUpdateHarness(t, "")
	if err := os.Remove(h.dir); err != nil {
		t.Fatal(err)
	}
	// The database keeps this directory in existence.
	if err := os.MkdirAll(h.deps.StoreDir, 0700); err != nil {
		t.Fatal(err)
	}
	h.publishRelease(t, newVersion, nil)
	if _, _, err := h.updater.Install(t.Context(), newVersion); err != nil {
		t.Fatal(err)
	}
	h.assertTree(t, h.installed(map[string]string{}, newVersion))
}

func TestInstallComparesAbsoluteStoreDirectories(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		isRunningRelative, isReportedRelative bool
	}{{"running process uses a relative path", true, false}, {"release reports a relative path", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "")
			h.publishRelease(t, newVersion, nil)
			t.Chdir(filepath.Dir(h.deps.StoreDir))
			relative := "./" + filepath.Base(h.deps.StoreDir) + "/"
			if tc.isRunningRelative {
				h.deps.StoreDir = relative
			}
			if tc.isReportedRelative {
				h.checkResult.StoreDir = relative
			}
			h.checkResult.Migrates = false
			for _, step := range []string{"download", "reuse"} {
				if _, migrates, err := h.updater.Install(t.Context(), newVersion); err != nil || migrates {
					t.Fatalf("%s: Install = %t, %v, want false", step, migrates, err)
				}
			}
		})
	}
}

func TestInstallFailures(t *testing.T) {
	const source = "download/" + newVersion + "/"
	failure := errors.New("database is newer")
	for _, tc := range []struct {
		name, wantErr string
		target        string // Defaults to newVersion.
		manifest      func(manifest, entry map[string]any)
		sabotage      func(*updateHarness)
		wantChecks    int
	}{
		{name: "invalid version", target: "../" + newVersion, wantErr: "invalid release version"},
		{name: "prerelease", target: newVersion + "-rc1", wantErr: "invalid release version"},
		{
			name: "manifest missing", wantErr: "404",
			sabotage: func(h *updateHarness) { delete(h.files, source+manifestName) },
		},
		{
			name: "program larger than signed", wantErr: "larger than",
			sabotage: func(h *updateHarness) { h.files[source+"asset"] = append(h.files[source+"asset"], 'x') },
		},
		{
			name: "program shorter than signed", wantErr: "bytes, want",
			sabotage: func(h *updateHarness) { h.files[source+"asset"] = h.files[source+"asset"][1:] },
		},
		{
			name: "wrong hash", wantErr: "hash does not match",
			sabotage: func(h *updateHarness) { h.files[source+"asset"][0] ^= 1 },
		},
		{
			name: "wrong signature", wantErr: "signature does not match",
			sabotage: func(h *updateHarness) { h.files[source+signatureName][0] ^= 1 },
		},
		{
			name: "manifest of another version", wantErr: "manifest is for version",
			manifest: func(m, _ map[string]any) { m["version"] = "v1.0.6" },
		},
		{
			name: "platform missing", wantErr: "no program for",
			manifest: func(m, _ map[string]any) { m["files"] = map[string]any{} },
		},
		{name: "name with slash", wantErr: "invalid program name", manifest: func(_, e map[string]any) { e["name"] = "a/asset" }},
		{name: "name with backslash", wantErr: "invalid program name", manifest: func(_, e map[string]any) { e["name"] = `a\asset` }},
		{name: "name of parent directory", wantErr: "invalid program name", manifest: func(_, e map[string]any) { e["name"] = ".." }},
		{name: "name missing", wantErr: "invalid program name", manifest: func(_, e map[string]any) { delete(e, "name") }},
		{name: "signed size too large", wantErr: "program size", manifest: func(_, e map[string]any) { e["size"] = 64<<20 + 1 }},
		{name: "signed size zero", wantErr: "program size", manifest: func(_, e map[string]any) { e["size"] = 0 }},
		{name: "signed size negative", wantErr: "program size", manifest: func(_, e map[string]any) { e["size"] = -1 }},
		{
			name: "program missing", wantErr: "404",
			sabotage: func(h *updateHarness) { delete(h.files, source+"asset") },
		},
		{
			name: "connection lost", wantErr: "unexpected EOF",
			sabotage: func(h *updateHarness) {
				h.handlers[source+"asset"] = func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", "1000")
					_, _ = w.Write([]byte("publ"))
				}
			},
		},
		{
			name: "check fails", wantErr: failure.Error(), wantChecks: 1,
			sabotage: func(h *updateHarness) { h.checkErr = failure },
		},
		{
			name: "check reports another version", wantErr: `"v1.0.6"`, wantChecks: 1,
			sabotage: func(h *updateHarness) { h.checkResult.Version = "v1.0.6" },
		},
		{
			name: "check reports another data directory", wantErr: "elsewhere", wantChecks: 1,
			sabotage: func(h *updateHarness) { h.checkResult.StoreDir = filepath.Join(h.deps.StoreDir, "elsewhere") },
		},
		{
			name: "staging sync fails", wantErr: "sync failed", wantChecks: 1,
			sabotage: func(h *updateHarness) { h.syncDir = func(string) error { return errors.New("sync failed") } },
		},
	} {
		for _, isDamaged := range []bool{false, true} {
			name := tc.name
			if isDamaged {
				name += " while replacing a damaged release"
			}
			t.Run(name, func(t *testing.T) {
				h := newUpdateHarness(t, oldVersion)
				h.install(t, oldVersion)
				h.putState(t, stateJSON(imageVersion, oldVersion, newVersion, false))
				if isDamaged {
					h.install(t, newVersion)
					h.writeFile(t, newVersion+"/"+programName, []byte("damaged"))
				}
				before := h.tree(t)
				h.publishRelease(t, newVersion, tc.manifest)
				if tc.sabotage != nil {
					tc.sabotage(h)
				}
				target := newVersion
				if tc.target != "" {
					target = tc.target
				}
				_, _, err := h.updater.Install(t.Context(), target)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "secret") {
					t.Errorf("Install = %v, want an error about %q without the response body", err, tc.wantErr)
				}
				h.assertTree(t, before)
				if len(h.checks) != tc.wantChecks {
					t.Errorf("program ran %d times, want %d", len(h.checks), tc.wantChecks)
				}
			})
		}
	}
}

func TestInstallFailuresWhilePublishing(t *testing.T) {
	t.Run("rename", func(t *testing.T) {
		h := newUpdateHarness(t, "")
		h.publishRelease(t, newVersion, nil)
		h.syncDir = os.RemoveAll
		if _, _, err := h.updater.Install(t.Context(), newVersion); err == nil {
			t.Error("Install succeeded")
		}
		h.assertTree(t, map[string]string{})
	})
	t.Run("final sync", func(t *testing.T) {
		h := newUpdateHarness(t, "")
		h.publishRelease(t, newVersion, nil)
		failure := errors.New("sync failed")
		h.syncDir = func(path string) error {
			if path == h.dir {
				return failure
			}
			return nil
		}
		if _, _, err := h.updater.Install(t.Context(), newVersion); !errors.Is(err, failure) {
			t.Errorf("Install = %v, want %v", err, failure)
		}
		h.assertTree(t, h.installed(map[string]string{}, newVersion))
	})
}

func TestInstallStopsReadingAtSignedSize(t *testing.T) {
	h := newUpdateHarness(t, "")
	h.publishRelease(t, newVersion, nil)
	body := strings.NewReader(string(releaseProgram(newVersion)) + strings.Repeat("x", 1<<20))
	h.updater.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		response := w.Result()
		if strings.HasSuffix(r.URL.Path, "/asset") {
			response.Body = io.NopCloser(body)
		}
		return response, nil
	})
	if _, _, err := h.updater.Install(t.Context(), newVersion); err == nil {
		t.Error("Install accepted an oversized program")
	}
	// One byte more than the signed size shows that the program is too large.
	if body.Len() < 1<<20-1 {
		t.Errorf("read %d bytes beyond the signed size, want at most 1", 1<<20-body.Len())
	}
	h.assertTree(t, map[string]string{})
}

func TestInstallReusesIntactRelease(t *testing.T) {
	failure := errors.New("database is newer")
	for _, tc := range []struct {
		name, wantErr string
		sabotage      func(*updateHarness)
	}{
		{"check passes", "", func(*updateHarness) {}},
		{"check fails", failure.Error(), func(h *updateHarness) { h.checkErr = failure }},
		{"another version", `"v1.0.6"`, func(h *updateHarness) { h.checkResult.Version = "v1.0.6" }},
		{"another data directory", "elsewhere", func(h *updateHarness) {
			h.checkResult.StoreDir = filepath.Join(h.deps.StoreDir, "elsewhere")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "")
			h.install(t, newVersion)
			before := h.tree(t)
			tc.sabotage(h)
			_, migrates, err := h.updater.Install(t.Context(), newVersion)
			if tc.wantErr == "" && (err != nil || !migrates) {
				t.Errorf("Install = %t, %v, want true", migrates, err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("Install = %v, want an error about %s", err, tc.wantErr)
			}
			assertRuns(t, "check", h.checks, programRun{version: newVersion})
			h.assertRequests(t)
			h.assertTree(t, before)
		})
	}
}

func TestInstallReplacesDamagedRelease(t *testing.T) {
	h := newUpdateHarness(t, "")
	h.install(t, newVersion)
	h.writeFile(t, newVersion+"/"+programName, []byte("damaged"))
	h.writeFile(t, newVersion+"/leftover", nil)
	h.publishRelease(t, newVersion, nil)
	if _, _, err := h.updater.Install(t.Context(), newVersion); err != nil {
		t.Fatal(err)
	}
	h.assertTree(t, h.installed(map[string]string{}, newVersion))
}

func TestInstallCleansReleaseDirectory(t *testing.T) {
	const running, current, previous, target, unused = "v1.0.9", "v1.0.8", "v1.0.7", "v1.0.10", "v1.0.6-edge.3"
	installed := []string{running, current, previous, target, unused}
	for _, tc := range []struct {
		name, state string
		kept        []string
		wantError   bool
	}{
		{"referenced", stateJSON(imageVersion, current, previous, false), []string{running, current, previous, target}, false},
		{"state of another image", stateJSON("v0.0.1", current, previous, true), []string{running, current, previous, target}, false},
		{"no state", "", []string{running, target}, false},
		{"corrupt state", "{", installed, true},
		{"incomplete state", `{"current":"v1.0.8"}`, installed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, running)
			if tc.state != "" {
				h.putState(t, tc.state)
			}
			for _, name := range []string{
				"notes.txt", "v1.0.5", "backup/file", "v1.0.6-rc1/yabot", "v1.0.6.tmp.old/yabot", "xv1.0.6/yabot",
			} {
				h.writeFile(t, name, []byte("unrelated"))
			}
			for _, version := range installed {
				h.install(t, version)
			}
			want := h.tree(t)
			maps.DeleteFunc(want, func(path, _ string) bool {
				version, _, isDir := strings.Cut(path, "/")
				return isDir && slices.Contains(installed, version) && !slices.Contains(tc.kept, version)
			})
			for _, version := range []string{unused, target, current, "v1.0.4"} {
				h.writeFile(t, version+".tmp/"+programName, []byte("unfinished"))
			}
			h.checkResult.Version = target
			if _, _, err := h.updater.Install(t.Context(), target); err != nil {
				t.Fatal(err)
			}
			h.assertTree(t, want)
			h.assertErrorLogged(t, tc.wantError)
		})
	}
}

func TestInstallCanceled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(h *updateHarness, cancel context.CancelFunc)
	}{
		{"during download", func(h *updateHarness, cancel context.CancelFunc) {
			h.handlers["download/"+newVersion+"/asset"] = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1000")
				_, _ = w.Write([]byte("publ"))
				_ = http.NewResponseController(w).Flush()
				cancel()
				<-r.Context().Done()
			}
		}},
		{"during check", func(h *updateHarness, cancel context.CancelFunc) {
			h.runProgram = func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "")
			h.publishRelease(t, newVersion, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tc.block(h, cancel)
			if _, _, err := h.updater.Install(ctx, newVersion); !errors.Is(err, context.Canceled) {
				t.Errorf("Install = %v, want canceled", err)
			}
			h.assertTree(t, map[string]string{})
		})
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// serveInMemory avoids the network, whose reads would keep a synctest bubble from becoming idle.
func (h *updateHarness) serveInMemory(before func(*http.Request) error) {
	h.updater.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if err := before(r); err != nil {
			return nil, err
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result(), nil
	})
}

type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestDownloadTimeouts(t *testing.T) {
	assertTimeout := func(t *testing.T, start time.Time, err error, want time.Duration) {
		t.Helper()
		if got := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || got != want {
			t.Errorf("failed with %v after %v, want a timeout after %v", err, got, want)
		}
	}
	t.Run("manifest and signature together", func(t *testing.T) {
		h := newUpdateHarness(t, "")
		h.publishManifest(t, "latest/download", map[string]any{"version": newVersion})
		synctest.Test(t, func(t *testing.T) {
			h.serveInMemory(func(r *http.Request) error {
				select {
				case <-time.After(10 * time.Second):
					return nil
				case <-r.Context().Done():
					return r.Context().Err()
				}
			})
			start := time.Now()
			_, _, err := h.updater.Latest(t.Context(), Stable)
			assertTimeout(t, start, err, 15*time.Second)
		})
	})
	t.Run("program", func(t *testing.T) {
		h := newUpdateHarness(t, "")
		h.publishRelease(t, newVersion, nil)
		synctest.Test(t, func(t *testing.T) {
			h.updater.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				response := w.Result()
				if strings.HasSuffix(r.URL.Path, "/asset") {
					response.Body = io.NopCloser(stalledBody{r.Context()})
				}
				return response, nil
			})
			start := time.Now()
			_, _, err := h.updater.Install(t.Context(), newVersion)
			assertTimeout(t, start, err, 5*time.Minute)
		})
		h.assertTree(t, map[string]string{})
	})
}

func TestReadinessWatchesUpdates(t *testing.T) {
	h := newUpdateHarness(t, "")
	publish := func(version string) {
		h.publishManifest(t, "latest/download", map[string]any{"version": version})
	}
	onStable := func() Channel { return Stable }
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h.serveInMemory(func(*http.Request) error { return nil })
		var announced []string
		r := NewReadiness(ReadinessDeps{Manager: h.Manager, Updater: h.updater, Channel: onStable, OnUpdate: func(version string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			announced = append(announced, version)
		}, OnReady: func(bool) {
			if len(announced) != 0 {
				t.Error("announced an update before reporting readiness")
			}
		}})
		expect := func(when string, wantChecks int, want ...string) {
			t.Helper()
			synctest.Wait()
			h.mu.Lock()
			defer h.mu.Unlock()
			checks := 0
			for _, path := range h.requests {
				if path == "latest/download/"+manifestName {
					checks++
				}
			}
			if checks != wantChecks || !slices.Equal(announced, want) {
				t.Errorf("%s: %d checks announced %q, want %d and %q", when, checks, announced, wantChecks, want)
			}
		}
		publish(newVersion)
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		r.PollSucceeded()
		time.Sleep(readyDelay - time.Second)
		expect("before ready", 0)
		time.Sleep(time.Second)
		expect("ready", 1, newVersion)
		if !r.Ready() {
			t.Error("not ready")
		}
		time.Sleep(6*time.Hour - time.Second)
		expect("before the next period", 1, newVersion)
		time.Sleep(time.Second)
		expect("same version", 2, newVersion)
		h.mu.Lock()
		clear(h.files)
		h.mu.Unlock()
		time.Sleep(6 * time.Hour)
		expect("failed check", 3, newVersion)
		if logs := h.logs.String(); !strings.Contains(logs, "404") || strings.Contains(logs, "level=ERROR") {
			t.Errorf("failure is not logged as information: %s", logs)
		}
		publish("v1.0.6")
		time.Sleep(6 * time.Hour)
		expect("newer version", 4, newVersion, "v1.0.6")
		publish(newVersion)
		time.Sleep(6 * time.Hour)
		expect("withdrawn version", 5, newVersion, "v1.0.6")
		publish(imageVersion)
		time.Sleep(6 * time.Hour)
		expect("running version", 6, newVersion, "v1.0.6")
		cancel()
		if err := r.Stop(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

func TestReadinessChecksNow(t *testing.T) {
	const edgeVersion = "v1.0.6-edge.1"
	h := newUpdateHarness(t, "")
	h.publishManifest(t, "latest/download", map[string]any{"version": newVersion})
	h.publishManifest(t, "download/edge", map[string]any{"version": edgeVersion})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var manifests, announced []string
		h.serveInMemory(func(r *http.Request) error {
			if source, ok := strings.CutSuffix(r.URL.Path, "/"+manifestName); ok {
				manifests = append(manifests, source)
				time.Sleep(time.Second)
			}
			return nil
		})
		var channel atomic.Value
		channel.Store(Stable)
		r := NewReadiness(ReadinessDeps{
			Manager: h.Manager, Updater: h.updater, Channel: func() Channel { return channel.Load().(Channel) },
			OnUpdate: func(version string) { announced = append(announced, version) },
		})
		expect := func(when string, want ...string) {
			t.Helper()
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if !slices.Equal(manifests, want) {
				t.Errorf("%s: checked %q, want %q", when, manifests, want)
			}
		}
		const stable, edge = "/latest/download", "/download/edge"
		r.CheckNow()
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		r.CheckNow()
		expect("before ready")
		r.PollSucceeded()
		time.Sleep(readyDelay)
		expect("ready", stable)
		for range 3 {
			r.CheckNow()
		}
		synctest.Wait() // The check is waiting for its manifest.
		channel.Store(Edge)
		for range 3 {
			r.CheckNow()
		}
		expect("requests during a check", stable, stable, edge)
		if want := []string{newVersion, newVersion, edgeVersion}; !slices.Equal(announced, want) {
			t.Errorf("announced %q, want %q", announced, want)
		}
		cancel()
		if err := r.Stop(t.Context()); err != nil {
			t.Error(err)
		}
		for range 3 {
			r.CheckNow()
		}
		expect("stopped", stable, stable, edge)
	})
}

func TestReadinessStopsDuringUpdateCheck(t *testing.T) {
	h := newUpdateHarness(t, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		isChecking := false
		h.serveInMemory(func(r *http.Request) error {
			isChecking = true
			<-r.Context().Done()
			return r.Context().Err()
		})
		r := NewReadiness(ReadinessDeps{Manager: h.Manager, Updater: h.updater, Channel: func() Channel { return Stable }})
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		r.PollSucceeded()
		time.Sleep(readyDelay)
		synctest.Wait()
		if !isChecking {
			t.Fatal("no check in progress")
		}
		start := time.Now()
		cancel()
		if err := r.Stop(t.Context()); err != nil || time.Since(start) != 0 {
			t.Errorf("Stop = %v after %v, want an immediate return", err, time.Since(start))
		}
	})
}

func TestReadinessWithoutUpdaterStaysOffline(t *testing.T) {
	h := newUpdateHarness(t, newVersion)
	h.putState(t, stateJSON(imageVersion, newVersion, "", true))
	synctest.Test(t, func(t *testing.T) {
		r := NewReadiness(ReadinessDeps{Manager: h.Manager, OnUpdate: func(string) { t.Error("announced an update") }})
		if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.PollSucceeded()
		time.Sleep(24 * time.Hour)
		if err := r.Stop(t.Context()); err != nil || !r.Ready() {
			t.Errorf("Stop = %v, ready = %t", err, r.Ready())
		}
	})
	if got, want := h.stateText(t), stateJSON(imageVersion, newVersion, "", false); got != want {
		t.Errorf("state = %s, want %s", got, want)
	}
	h.assertRequests(t)
}
