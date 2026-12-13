// Package catalogindex builds the plugin repository index (index.json) that a
// Silo server reads when an administrator adds this repository under
// Plugins > Catalog.
package catalogindex

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

type index struct {
	Plugins []packageEntry `json:"plugins"`
}

type packageEntry struct {
	Manifest     *pluginv1.PluginManifest `json:"manifest"`
	RepoURL      string                   `json:"repo_url,omitempty"`
	ChecksumsURL string                   `json:"checksums_url,omitempty"`
	Binaries     map[string]binary        `json:"binaries,omitempty"`
	BundleURL    string                   `json:"bundle_url,omitempty"`
}

type binary struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum"`
}

const bundleName = "plugin.sigstore.json"

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// Options describes one release.
type Options struct {
	ManifestJSON []byte
	Repository   string
	Tag          string
	DistDir      string
}

// Generate validates a release and returns its indented index.json bytes.
func Generate(opts Options) ([]byte, error) {
	if !repoPattern.MatchString(opts.Repository) || strings.Contains(opts.Repository, "..") {
		return nil, fmt.Errorf("repository %q must be in owner/name form", opts.Repository)
	}
	manifest, err := publicmanifest.Load(opts.ManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("load manifest: %w", err)
	}
	if want := "v" + manifest.GetVersion(); opts.Tag != want {
		return nil, fmt.Errorf("tag %q does not match manifest version %q", opts.Tag, manifest.GetVersion())
	}
	root, err := os.OpenRoot(opts.DistDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	checksumsFile, err := root.Open("checksums.txt")
	if err != nil {
		return nil, err
	}
	defer func() { _ = checksumsFile.Close() }()
	checksums, err := parseChecksums(checksumsFile)
	if err != nil {
		return nil, err
	}

	base := "https://github.com/" + opts.Repository + "/releases/download/" + url.PathEscape(opts.Tag) + "/"
	binaries := map[string]binary{}
	for _, platform := range manifest.GetSupportedPlatforms() {
		key := platform.GetOs() + "/" + platform.GetArch()
		if _, dup := binaries[key]; dup {
			return nil, fmt.Errorf("manifest declares platform %s twice", key)
		}
		name := "plugin-" + platform.GetOs() + "-" + platform.GetArch()
		want, ok := checksums[name]
		if !ok {
			return nil, fmt.Errorf("checksums.txt has no entry for %s", name)
		}
		got, err := fileSHA256(root, name)
		if err != nil {
			return nil, err
		}
		if got != want {
			return nil, fmt.Errorf("%s does not match its checksum in checksums.txt", name)
		}
		binaries[key] = binary{URL: base + name, Checksum: want}
	}
	if len(binaries) == 0 {
		return nil, fmt.Errorf("manifest declares no supported platforms")
	}
	if _, err := root.Stat(bundleName); err != nil {
		return nil, fmt.Errorf("signature bundle: %w", err)
	}

	manifest.Checksum = ""
	out := index{Plugins: []packageEntry{{
		Manifest:     manifest,
		RepoURL:      "https://github.com/" + opts.Repository,
		ChecksumsURL: base + "checksums.txt",
		Binaries:     binaries,
		BundleURL:    base + bundleName,
	}}}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func parseChecksums(r io.Reader) (map[string]string, error) {
	checksums := map[string]string{}
	scanner := bufio.NewScanner(r)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 2 || !sha256Pattern.MatchString(strings.ToLower(fields[0])) {
			return nil, fmt.Errorf("checksums.txt line %d: want \"<sha256>  <file>\"", line)
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("checksums.txt line %d: invalid file name %q", line, name)
		}
		if _, dup := checksums[name]; dup {
			return nil, fmt.Errorf("checksums.txt line %d: %s listed twice", line, name)
		}
		checksums[name] = strings.ToLower(fields[0])
	}
	return checksums, scanner.Err()
}

func fileSHA256(root *os.Root, name string) (string, error) {
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
