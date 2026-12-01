// Package packaging builds Helico native plugin archives.
package packaging

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	pluginName    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	pluginVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$`)
)

// Options selects the plugin, target platform and output directory.
type Options struct {
	Source string
	Name   string
	GOOS   string
	GOARCH string
	Output string
	// Version optionally requires the manifest version to match a release tag.
	Version string
	// ArchiveName overrides the default versioned ZIP name for bundled installs.
	ArchiveName string
}

// Build builds one plugin from its manifest and assembles its release ZIP.
func Build(options Options) (string, error) {
	if !pluginName.MatchString(options.Name) {
		return "", errors.New("invalid plugin name")
	}
	if options.GOOS != "linux" && options.GOOS != "windows" && options.GOOS != "darwin" ||
		options.GOARCH != "amd64" && options.GOARCH != "arm64" {
		return "", errors.New("unsupported native plugin target")
	}
	source, err := filepath.Abs(options.Source)
	if err != nil {
		return "", err
	}
	relative := filepath.Join("plugins", options.Name)
	dir := filepath.Join(source, relative)
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return "", err
	}
	var entry struct {
		ID, Version string
		Entry       struct {
			Runtime string `json:"runtime"`
			Main    string `json:"main"`
		}
		Contributes struct {
			Pages []struct{ Entry string }
		}
	}
	if err := json.Unmarshal(manifest, &entry); err != nil {
		return "", err
	}
	if entry.ID != "helico."+options.Name || !pluginName.MatchString(entry.Entry.Main) ||
		entry.Entry.Runtime != "go" || !pluginVersion.MatchString(entry.Version) {
		return "", errors.New("invalid first-party Go plugin manifest")
	}
	if options.Version != "" && entry.Version != options.Version {
		return "", fmt.Errorf("manifest version %s does not match release version %s", entry.Version, options.Version)
	}
	if options.GOOS == "windows" {
		entry.Entry.Main += ".exe"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &fields); err != nil {
		return "", err
	}
	fields["entry"], err = json.Marshal(entry.Entry)
	if err != nil {
		return "", err
	}
	manifest, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp("", "helico-plugin-"+options.Name+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	command := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-ldflags", "-s -w", "-o", filepath.Join(stage, entry.Entry.Main), "./"+filepath.ToSlash(relative))
	command.Dir = source
	command.Env = append(os.Environ(), "GOOS="+options.GOOS, "GOARCH="+options.GOARCH, "CGO_ENABLED=0")
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), append(manifest, '\n'), 0600); err != nil {
		return "", err
	}
	license, err := os.ReadFile(filepath.Join(dir, "LICENSE"))
	if errors.Is(err, os.ErrNotExist) {
		license, err = os.ReadFile(filepath.Join(source, "LICENSE"))
	}
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(stage, "LICENSE"), license, 0600); err != nil {
		return "", err
	}
	for _, page := range entry.Contributes.Pages {
		folder := path.Dir(page.Entry)
		if folder == "." || !fs.ValidPath(folder) || strings.ContainsAny(folder, "\\:") {
			return "", errors.New("invalid plugin page folder")
		}
		target := filepath.Join(stage, filepath.FromSlash(folder))
		if err := os.CopyFS(target, os.DirFS(filepath.Join(dir, filepath.FromSlash(folder)))); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	archiveName := options.ArchiveName
	if archiveName == "" {
		archiveName = fmt.Sprintf("%s-%s-%s-%s.zip", entry.ID, entry.Version, options.GOOS, options.GOARCH)
	}
	if !filepath.IsLocal(archiveName) || filepath.Base(archiveName) != archiveName || filepath.Ext(archiveName) != ".zip" {
		return "", errors.New("invalid plugin archive name")
	}
	filename := filepath.Join(options.Output, archiveName)
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		return "", err
	}
	zipFile, err := os.CreateTemp(filepath.Dir(filename), ".plugin-*.zip")
	if err != nil {
		return "", err
	}
	defer os.Remove(zipFile.Name())
	writer := zip.NewWriter(zipFile)
	total, files := int64(0), 0
	err = fs.WalkDir(os.DirFS(stage), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		files++
		if !info.Mode().IsRegular() || total > 32*1024*1024 || files > 2048 {
			return errors.New("native plugin exceeds package limits or contains a special file")
		}
		input, err := os.Open(filepath.Join(stage, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		defer input.Close()
		target, err := writer.Create(name)
		if err != nil {
			return err
		}
		_, err = io.Copy(target, input)
		return err
	})
	if err := errors.Join(err, writer.Close(), zipFile.Close()); err != nil {
		return "", err
	}
	if err := os.Chmod(zipFile.Name(), 0644); err != nil {
		return "", err
	}
	return filename, os.Rename(zipFile.Name(), filename)
}
