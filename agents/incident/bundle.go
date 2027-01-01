package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Manifest describes the incident bundle contents.
type Manifest struct {
	IncidentID  string    `json:"incident_id"`
	InfraKey    string    `json:"infra_key"`
	Description string    `json:"description"`
	Timestamp   time.Time `json:"timestamp"`
	Layers      []string  `json:"layers"`
	Errors      []string  `json:"errors,omitempty"`
	// TraceID cross-references this bundle back to its audit trace — set from
	// currentTraceStore when available. Independent of IncidentID above (this
	// bundle's own locally-generated identity, used for its tarball filename)
	// and of the caller-supplied incidents-table ID (CreateIncidentBundleArgs.IncidentID,
	// v0.29 incident-entity design, Phase 3) — three distinct identifiers that
	// happen to share a bundle, not the same concept under different names.
	TraceID string `json:"trace_id,omitempty"`

	// BundleFormat is 2 for a bundle that carries structured files (Structured below) and 0 for one made before they existed. It
	// is what a reader checks first: a reader that does not know the format reads nothing from the bundle but the manifest.
	BundleFormat int `json:"bundle_format,omitempty"`
	// Structured lists the machine-readable files, each with a digest and the schema version of its shape. They are the ONLY part of
	// a bundle a program reads: the text layers are for a person and can hold query text. A reader verifies each digest, and takes
	// from the file only what its schema allows.
	Structured []StructuredFile `json:"structured,omitempty"`
	// HostLayersScope says what the os and storage layers describe. They are read on the machine the incident agent runs on, which
	// is the database's host only when the two are the same machine; "incident_agent_machine" says so, so that they are not taken
	// for the database's host.
	HostLayersScope string `json:"host_layers_scope,omitempty"`
}

// BundleFormatStructured is the bundle format that carries structured files.
const BundleFormatStructured = 2

// HostLayersIncidentAgentMachine is the scope of the os and storage layers.
const HostLayersIncidentAgentMachine = "incident_agent_machine"

// StructuredFile is one machine-readable file in a bundle.
type StructuredFile struct {
	Path          string `json:"path"` // relative to the bundle's directory, e.g. facts/source_facts.json
	Kind          string `json:"kind"` // source_facts
	SchemaVersion int    `json:"schema_version"`
	SHA256        string `json:"sha256"`
}

// assembleTarball creates a .tar.gz bundle from collected layer data.
// layers is a map of layer name → (filename → content).
// Returns the path to the written tarball.
func assembleTarball(manifest Manifest, layers map[string]map[string]string, outputDir string) (string, error) {
	return assembleBundle(manifest, layers, nil, outputDir)
}

// assembleBundle is assembleTarball with structured files: each is written at its path under the bundle's directory. The manifest
// must already list them (with their digests): this writes what it is given and does not describe it.
func assembleBundle(manifest Manifest, layers map[string]map[string]string, structured map[string][]byte, outputDir string) (string, error) {
	ts := manifest.Timestamp.Format("20060102-150405")
	prefix := fmt.Sprintf("incident-%s-%s", manifest.IncidentID, ts)
	filename := prefix + ".tar.gz"
	outPath := filepath.Join(outputDir, filename)

	f, err := os.Create(outPath)
	if err != nil {
		return "", fmt.Errorf("failed to create tarball: %v", err)
	}
	defer f.Close()

	gw := gzip.NewWriter(f)
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	// Write manifest.json
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal manifest: %v", err)
	}
	if err := addFileToTar(tw, filepath.Join(prefix, "manifest.json"), manifestJSON); err != nil {
		return "", err
	}

	// Write the structured files, in a fixed order. A path that would leave the bundle's directory is refused before anything is
	// written: a reader trusts these paths to be inside it.
	paths := make([]string, 0, len(structured))
	for p := range structured {
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "..") {
			return "", fmt.Errorf("structured file path %q is not a plain path inside the bundle", p)
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := addFileToTar(tw, filepath.Join(prefix, filepath.FromSlash(p)), structured[p]); err != nil {
			return "", err
		}
	}

	// Write layer files
	for layerName, files := range layers {
		for fname, content := range files {
			path := filepath.Join(prefix, layerName, fname)
			if err := addFileToTar(tw, path, []byte(content)); err != nil {
				return "", err
			}
		}
	}

	// Write errors.txt if there were any errors
	if len(manifest.Errors) > 0 {
		errContent := strings.Join(manifest.Errors, "\n")
		if err := addFileToTar(tw, filepath.Join(prefix, "errors.txt"), []byte(errContent)); err != nil {
			return "", err
		}
	}

	return outPath, nil
}

// addFileToTar writes a single file entry to the tar archive.
func addFileToTar(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0644,
		Size:    int64(len(data)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("failed to write tar header for %s: %v", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("failed to write tar content for %s: %v", name, err)
	}
	return nil
}
