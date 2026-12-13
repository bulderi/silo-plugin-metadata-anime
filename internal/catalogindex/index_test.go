package catalogindex_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/proto"

	"github.com/bulderi/silo-plugin-metadata-anime/internal/catalogindex"
)

var wantSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func readManifest(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeDist(t *testing.T, manifestJSON []byte) (dir string, tag string) {
	t.Helper()
	manifest, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	var lines []string
	for _, p := range manifest.GetSupportedPlatforms() {
		name := "plugin-" + p.GetOs() + "-" + p.GetArch()
		body := []byte("binary for " + name)
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		lines = append(lines, hex.EncodeToString(sum[:])+"  "+name)
	}
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.sigstore.json"), []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, "v" + manifest.GetVersion()
}

type siloRepositoryIndex struct {
	Plugins []struct {
		Manifest     *pluginv1.PluginManifest `json:"manifest"`
		RepoURL      string                   `json:"repo_url,omitempty"`
		ArchiveURL   string                   `json:"archive_url,omitempty"`
		ChecksumsURL string                   `json:"checksums_url,omitempty"`
		Binaries     map[string]struct {
			URL      string `json:"url"`
			Checksum string `json:"checksum"`
		} `json:"binaries,omitempty"`
		BundleURL string `json:"bundle_url,omitempty"`
	} `json:"plugins"`
}

func TestIndexDecodesTheWaySiloReadsIt(t *testing.T) {
	manifestJSON := readManifest(t)
	dist, tag := writeDist(t, manifestJSON)
	data, err := catalogindex.Generate(catalogindex.Options{
		ManifestJSON: manifestJSON,
		Repository:   "bulderi/silo-plugin-metadata-anime",
		Tag:          tag,
		DistDir:      dist,
	})
	if err != nil {
		t.Fatal(err)
	}

	var decoded siloRepositoryIndex
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Silo could not decode the index: %v", err)
	}
	if len(decoded.Plugins) != 1 {
		t.Fatalf("plugins = %d, want 1", len(decoded.Plugins))
	}
	entry := decoded.Plugins[0]
	want, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	want.Checksum = ""
	if !proto.Equal(entry.Manifest, want) {
		t.Fatalf("decoded manifest differs from manifest.json:\n got %v\nwant %v", entry.Manifest, want)
	}
	if err := publicmanifest.Validate(entry.Manifest); err != nil {
		t.Fatalf("decoded manifest does not validate: %v", err)
	}
	if entry.Manifest.GetChecksum() != "" {
		t.Error("the index must not advertise the manifest's checksum placeholder")
	}
	if entry.RepoURL != "https://github.com/bulderi/silo-plugin-metadata-anime" {
		t.Errorf("repo_url = %q", entry.RepoURL)
	}
	base := "https://github.com/bulderi/silo-plugin-metadata-anime/releases/download/" + tag + "/"
	if entry.ChecksumsURL != base+"checksums.txt" {
		t.Errorf("checksums_url = %q", entry.ChecksumsURL)
	}
	if entry.BundleURL != base+"plugin.sigstore.json" {
		t.Errorf("bundle_url = %q", entry.BundleURL)
	}
	if len(entry.Binaries) != len(want.GetSupportedPlatforms()) {
		t.Fatalf("binaries = %v", entry.Binaries)
	}
	for _, p := range want.GetSupportedPlatforms() {
		name := "plugin-" + p.GetOs() + "-" + p.GetArch()
		bin, ok := entry.Binaries[p.GetOs()+"/"+p.GetArch()]
		body, _ := os.ReadFile(filepath.Join(dist, name))
		sum := sha256.Sum256(body)
		if !ok || bin.URL != base+name || bin.Checksum != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: %+v", name, bin)
		}
	}
}

func TestGenerateAcceptsChecksumFormattingVariants(t *testing.T) {
	manifestJSON := readManifest(t)
	dist, tag := writeDist(t, manifestJSON)

	raw, err := os.ReadFile(filepath.Join(dist, "checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var rewritten []string
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if i == 0 {
			rewritten = append(rewritten, strings.ToUpper(fields[0])+" *"+fields[1], "")
		} else {
			rewritten = append(rewritten, fields[0]+"  "+fields[1])
		}
	}
	if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(strings.Join(rewritten, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	data, err := catalogindex.Generate(catalogindex.Options{
		ManifestJSON: manifestJSON,
		Repository:   "bulderi/silo-plugin-metadata-anime",
		Tag:          tag,
		DistDir:      dist,
	})
	if err != nil {
		t.Fatalf("Generate() rejected valid checksums.txt variant: %v", err)
	}
	var decoded siloRepositoryIndex
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	for key, bin := range decoded.Plugins[0].Binaries {
		if !wantSHA256.MatchString(bin.Checksum) {
			t.Errorf("%s checksum = %q, want lowercase 64-char hex", key, bin.Checksum)
		}
	}
}

func TestManifestFileItselfIsNotAValidIndexManifest(t *testing.T) {
	raw := `{"plugins":[{"manifest":` + string(readManifest(t)) + `}]}`
	var decoded siloRepositoryIndex
	if err := json.Unmarshal([]byte(raw), &decoded); err == nil {
		t.Fatal("expected encoding/json to reject string enum values")
	}
}

func mutateManifestPlatforms(t *testing.T, manifestJSON []byte, platforms []map[string]string) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(manifestJSON, &doc); err != nil {
		t.Fatal(err)
	}
	doc["supported_platforms"] = platforms
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGenerateRefusesInvalidReleases(t *testing.T) {
	manifestJSON := readManifest(t)
	validSum := strings.Repeat("a", 64)

	cases := map[string]func(t *testing.T, dist string, opts *catalogindex.Options){
		"tag does not match the manifest": func(_ *testing.T, _ string, o *catalogindex.Options) { o.Tag = "v9.9.9" },
		"binary does not match its checksum": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.WriteFile(filepath.Join(dist, "plugin-linux-amd64"), []byte("tampered"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"binary missing": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.Remove(filepath.Join(dist, "plugin-linux-arm64")); err != nil {
				t.Fatal(err)
			}
		},
		"platform missing from checksums.txt": func(t *testing.T, dist string, _ *catalogindex.Options) {
			data, _ := os.ReadFile(filepath.Join(dist, "checksums.txt"))
			var kept []string
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if !strings.HasSuffix(line, "plugin-darwin-arm64") {
					kept = append(kept, line)
				}
			}
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(strings.Join(kept, "\n")), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"signature bundle missing": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.Remove(filepath.Join(dist, "plugin.sigstore.json")); err != nil {
				t.Fatal(err)
			}
		},
		"repository not owner/name": func(_ *testing.T, _ string, o *catalogindex.Options) { o.Repository = "bulderi/../other" },
		"checksum line not hex": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte("nothex  plugin-linux-amd64\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"checksum line contains path separator": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(validSum+"  dir/plugin-linux-amd64\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"checksum line lists file twice": func(t *testing.T, dist string, _ *catalogindex.Options) {
			dup := validSum + "  plugin-linux-amd64\n" + validSum + "  plugin-linux-amd64\n"
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(dup), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"checksum line missing filename": func(t *testing.T, dist string, _ *catalogindex.Options) {
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(validSum+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"manifest declares platform twice": func(t *testing.T, _ string, o *catalogindex.Options) {
			o.ManifestJSON = mutateManifestPlatforms(t, manifestJSON, []map[string]string{
				{"os": "linux", "arch": "amd64"},
				{"os": "linux", "arch": "amd64"},
			})
		},
		"manifest declares no platforms": func(t *testing.T, _ string, o *catalogindex.Options) {
			o.ManifestJSON = mutateManifestPlatforms(t, manifestJSON, nil)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dist, tag := writeDist(t, manifestJSON)
			opts := catalogindex.Options{
				ManifestJSON: manifestJSON,
				Repository:   "bulderi/silo-plugin-metadata-anime",
				Tag:          tag,
				DistDir:      dist,
			}
			mutate(t, dist, &opts)
			if _, err := catalogindex.Generate(opts); err == nil {
				t.Fatal("Generate accepted a release it should refuse")
			}
		})
	}
}

func TestCommittedIndex(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "index.json"))
	if os.IsNotExist(err) {
		t.Skip("no index.json committed yet")
	}
	if err != nil {
		t.Fatal(err)
	}
	var decoded siloRepositoryIndex
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Silo could not decode index.json: %v", err)
	}
	if len(decoded.Plugins) != 1 {
		t.Fatalf("plugins = %d, want 1", len(decoded.Plugins))
	}
	entry := decoded.Plugins[0]
	if err := publicmanifest.Validate(entry.Manifest); err != nil {
		t.Fatalf("index manifest does not validate: %v", err)
	}
	current, err := publicmanifest.Load(readManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	if entry.Manifest.GetVersion() == current.GetVersion() && entry.Manifest.GetPluginId() != current.GetPluginId() {
		t.Fatalf("index plugin_id = %q, manifest.json has %q", entry.Manifest.GetPluginId(), current.GetPluginId())
	}
	if entry.Manifest.GetChecksum() != "" {
		t.Fatal("index.json must not advertise a manifest checksum placeholder")
	}
	repoURL := current.GetPresentation().GetSourceUrl()
	base := repoURL + "/releases/download/v" + entry.Manifest.GetVersion() + "/"
	if entry.RepoURL != repoURL || entry.ChecksumsURL != base+"checksums.txt" || entry.BundleURL != base+"plugin.sigstore.json" {
		t.Fatalf("repo_url %q, checksums_url %q, bundle_url %q (want %q)", entry.RepoURL, entry.ChecksumsURL, entry.BundleURL, repoURL)
	}
	if len(entry.Binaries) != len(entry.Manifest.GetSupportedPlatforms()) {
		t.Fatalf("binaries = %d, want %d", len(entry.Binaries), len(entry.Manifest.GetSupportedPlatforms()))
	}
	for _, p := range entry.Manifest.GetSupportedPlatforms() {
		bin, ok := entry.Binaries[p.GetOs()+"/"+p.GetArch()]
		if !ok || bin.URL != base+"plugin-"+p.GetOs()+"-"+p.GetArch() || !wantSHA256.MatchString(bin.Checksum) {
			t.Errorf("%s/%s: %+v", p.GetOs(), p.GetArch(), bin)
		}
	}
}
