package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ParsePack decodes a pack.yaml manifest strictly, rejecting unknown fields.
func ParsePack(raw []byte) (*CatalogPack, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("catalog: empty pack.yaml")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var pack CatalogPack
	if err := dec.Decode(&pack); err != nil {
		return nil, fmt.Errorf("catalog: parse pack.yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("catalog: unexpected extra document in pack.yaml: %w", err)
	} else if err == nil {
		return nil, errors.New("catalog: pack.yaml must contain exactly one YAML document")
	}
	return &pack, nil
}

// ParseSignature decodes a FailureSignature signature.yaml manifest strictly.
func ParseSignature(raw []byte) (*FailureSignature, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("catalog: empty signature.yaml")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var sig FailureSignature
	if err := dec.Decode(&sig); err != nil {
		return nil, fmt.Errorf("catalog: parse signature.yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("catalog: unexpected extra document in signature.yaml: %w", err)
	} else if err == nil {
		return nil, errors.New("catalog: signature.yaml must contain exactly one YAML document")
	}
	return &sig, nil
}

// MarshalPack encodes a CatalogPack into canonical YAML bytes.
func MarshalPack(pack CatalogPack) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(pack); err != nil {
		return nil, errors.Join(fmt.Errorf("catalog: marshal pack.yaml: %w", err), enc.Close())
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("catalog: close pack.yaml encoder: %w", err)
	}
	return buf.Bytes(), nil
}

// LoadPackDir reads a single Catalog v2 pack directory containing pack.yaml,
// its declared manifests (or signature.yaml), optional README.md, and optional
// evals/*.yaml fixtures.
func LoadPackDir(dir string) (*PackBundle, error) {
	cleanDir := filepath.Clean(dir)
	packPath := filepath.Join(cleanDir, "pack.yaml")
	// #nosec G304 -- caller supplies explicit catalog pack directory path
	packRaw, err := os.ReadFile(packPath)
	if err != nil {
		return nil, fmt.Errorf("catalog: read %s: %w", packPath, err)
	}
	pack, err := ParsePack(packRaw)
	if err != nil {
		return nil, fmt.Errorf("catalog: %s: %w", cleanDir, err)
	}

	manifestFiles := make(map[string]string)
	var combinedDocs []string
	var sigDoc *FailureSignature

	switch {
	case len(pack.Spec.Manifests) > 0:
		for _, mf := range pack.Spec.Manifests {
			cleanMF := filepath.ToSlash(filepath.Clean(mf))
			if cleanMF == "" || strings.HasPrefix(cleanMF, "/") || strings.HasPrefix(cleanMF, "..") {
				return nil, fmt.Errorf("catalog: invalid manifest path %q in %s", mf, packPath)
			}
			fullPath := filepath.Join(cleanDir, filepath.FromSlash(cleanMF))
			// #nosec G304 -- manifest path is validated relative inside cleanDir
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				return nil, fmt.Errorf("catalog: read manifest %s: %w", fullPath, readErr)
			}
			manifestFiles[cleanMF] = string(raw)
			combinedDocs = append(combinedDocs, strings.TrimSpace(string(raw)))
		}
	case pack.Metadata.Category == CategorySignatures && pack.Spec.Signature != nil && strings.TrimSpace(pack.Spec.Signature.File) != "":
		sigFile := filepath.ToSlash(filepath.Clean(pack.Spec.Signature.File))
		if strings.HasPrefix(sigFile, "/") || strings.HasPrefix(sigFile, "..") {
			return nil, fmt.Errorf("catalog: invalid signature file %q in %s", sigFile, packPath)
		}
		sigPath := filepath.Join(cleanDir, filepath.FromSlash(sigFile))
		// #nosec G304 -- signature file path is validated relative inside cleanDir
		sigRaw, readErr := os.ReadFile(sigPath)
		if readErr != nil {
			return nil, fmt.Errorf("catalog: read signature %s: %w", sigPath, readErr)
		}
		parsedSig, sigErr := ParseSignature(sigRaw)
		if sigErr != nil {
			return nil, fmt.Errorf("catalog: %s: %w", sigPath, sigErr)
		}
		sigDoc = parsedSig
		manifestFiles[sigFile] = string(sigRaw)
		combinedDocs = append(combinedDocs, strings.TrimSpace(string(sigRaw)))
	default:
		// Fallback for minimal packs shipping template.yaml directly.
		templatePath := filepath.Join(cleanDir, "template.yaml")
		// #nosec G304 -- template.yaml sits directly inside caller-supplied pack directory
		if templateRaw, readErr := os.ReadFile(templatePath); readErr == nil {
			manifestFiles["template.yaml"] = string(templateRaw)
			combinedDocs = append(combinedDocs, strings.TrimSpace(string(templateRaw)))
		}
	}

	var readme string
	readmePath := filepath.Join(cleanDir, "README.md")
	// #nosec G304 -- README.md sits directly inside caller-supplied pack directory
	if readmeRaw, rErr := os.ReadFile(readmePath); rErr == nil {
		readme = string(readmeRaw)
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return nil, fmt.Errorf("catalog: read %s: %w", readmePath, rErr)
	}

	evals, err := loadPackEvals(filepath.Join(cleanDir, "evals"))
	if err != nil {
		return nil, err
	}

	files, dirDigest, err := computeDirFilesAndDigest(cleanDir)
	if err != nil {
		return nil, err
	}

	templateYAML := strings.Join(combinedDocs, "\n---\n")
	if templateYAML != "" && !strings.HasSuffix(templateYAML, "\n") {
		templateYAML += "\n"
	}

	bundle := &PackBundle{
		Pack:          *pack,
		ManifestFiles: manifestFiles,
		TemplateYAML:  templateYAML,
		Signature:     sigDoc,
		ReadmeMD:      readme,
		Evals:         evals,
		Files:         files,
		Path:          pack.ID(),
		Digest:        dirDigest,
	}
	if pack.Metadata.Category == CategoryPlaybooks {
		bundle.FixturesDigest = ComputeFixturesDigestFromDir(cleanDir, pack.Spec.Evals)
	}
	return bundle, nil
}

func computeDirFilesAndDigest(dir string) ([]string, string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != dir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return relErr
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("catalog: walk pack dir %s: %w", dir, err)
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		// #nosec G304 -- relative path discovered inside dir via WalkDir
		raw, readErr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if readErr != nil {
			return nil, "", fmt.Errorf("catalog: read %s for digest: %w", f, readErr)
		}
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return files, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeFixturesDigestFromDir hashes the listed eval fixture files in path order,
// matching catalog/hack/catalogcheck.
func ComputeFixturesDigestFromDir(dir string, refs []EvalRef) string {
	if len(refs) == 0 {
		return ""
	}
	files := make([]string, 0, len(refs))
	for _, r := range refs {
		files = append(files, filepath.ToSlash(r.File))
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		// #nosec G304 -- eval file path within pack dir
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeFixturesDigestFromBundle hashes the bundle's eval fixtures in path order.
func ComputeFixturesDigestFromBundle(bundle *PackBundle) string {
	if bundle == nil || len(bundle.Pack.Spec.Evals) == 0 {
		return ""
	}
	files := make([]string, 0, len(bundle.Pack.Spec.Evals))
	for _, r := range bundle.Pack.Spec.Evals {
		files = append(files, filepath.ToSlash(r.File))
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		body, ok := bundle.Evals[f]
		if !ok {
			body, ok = bundle.Evals[strings.TrimPrefix(f, "evals/")]
		}
		if !ok {
			continue
		}
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write([]byte(body))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func loadPackEvals(evalsDir string) (map[string]string, error) {
	entries, err := os.ReadDir(evalsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("catalog: read evals dir %s: %w", evalsDir, err)
	}

	evals := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		filePath := filepath.Join(evalsDir, name)
		// #nosec G304 -- entry name comes from os.ReadDir of evalsDir
		raw, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("catalog: read eval fixture %s: %w", filePath, err)
		}
		evals[name] = string(raw)
	}
	if len(evals) == 0 {
		return nil, nil
	}
	return evals, nil
}

// LoadCatalogDir loads all packs from playbooks/, connectors/, signatures/, and
// validators/ under root and returns the sorted bundles together with a generated Index.
func LoadCatalogDir(root string) ([]*PackBundle, *Index, error) {
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog: stat catalog root %s: %w", cleanRoot, err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("catalog: %s is not a directory", cleanRoot)
	}

	var bundles []*PackBundle
	seen := make(map[string]string)
	for _, cat := range AllCategories() {
		catDir := filepath.Join(cleanRoot, string(cat))
		entries, err := os.ReadDir(catDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("catalog: read category dir %s: %w", catDir, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			packDir := filepath.Join(catDir, entry.Name())
			bundle, loadErr := LoadPackDir(packDir)
			if loadErr != nil {
				return nil, nil, loadErr
			}
			if bundle.Pack.Metadata.Category != cat {
				return nil, nil, fmt.Errorf("catalog: %s declares category %q inside %s/", packDir, bundle.Pack.Metadata.Category, cat)
			}
			if bundle.Pack.Metadata.Name != entry.Name() {
				return nil, nil, fmt.Errorf("catalog: %s declares name %q in directory %q", packDir, bundle.Pack.Metadata.Name, entry.Name())
			}
			id := bundle.Pack.ID()
			if prev, dup := seen[id]; dup {
				return nil, nil, fmt.Errorf("catalog: duplicate pack ID %q in %s and %s", id, prev, packDir)
			}
			seen[id] = packDir
			bundle.Path = string(cat) + "/" + entry.Name()
			bundles = append(bundles, bundle)
		}
	}

	sortBundles(bundles)
	idx := BuildIndex(filepath.Base(cleanRoot), "", bundles)
	return bundles, idx, nil
}

// ComputePackDigest computes a deterministic sha256 content digest for an in-memory PackBundle.
func ComputePackDigest(bundle *PackBundle) string {
	if bundle == nil {
		return ""
	}
	files := make(map[string][]byte)
	if packBytes, err := MarshalPack(bundle.Pack); err == nil {
		files["pack.yaml"] = packBytes
	}
	if len(bundle.ManifestFiles) > 0 {
		for name, body := range bundle.ManifestFiles {
			files[filepath.ToSlash(name)] = []byte(body)
		}
	} else if bundle.TemplateYAML != "" {
		files["template.yaml"] = []byte(bundle.TemplateYAML)
	}
	if bundle.ReadmeMD != "" {
		files["README.md"] = []byte(bundle.ReadmeMD)
	}
	for name, body := range bundle.Evals {
		rel := name
		if !strings.HasPrefix(rel, "evals/") {
			rel = "evals/" + rel
		}
		files[filepath.ToSlash(rel)] = []byte(body)
	}

	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)

	h := sha256.New()
	for _, f := range names {
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(files[f])
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// BuildIndex constructs a deterministically ordered Catalog v2 Index from loaded PackBundles.
func BuildIndex(catalogName, version string, bundles []*PackBundle) *Index {
	sorted := make([]*PackBundle, len(bundles))
	copy(sorted, bundles)
	sortBundles(sorted)

	categories := make(map[string]int, len(AllCategories()))
	for _, c := range AllCategories() {
		categories[string(c)] = 0
	}

	entries := make([]IndexEntry, 0, len(sorted))
	for _, b := range sorted {
		if b == nil {
			continue
		}
		if b.Digest == "" {
			b.Digest = ComputePackDigest(b)
		}
		if b.Pack.Metadata.Category == CategoryPlaybooks && b.FixturesDigest == "" {
			b.FixturesDigest = ComputeFixturesDigestFromBundle(b)
		}
		categories[string(b.Pack.Metadata.Category)]++
		entries = append(entries, IndexEntryFromBundle(b))
	}
	return &Index{
		SchemaVersion: IndexSchemaVersion,
		GeneratedAt:   time.Now().UTC().Truncate(time.Second),
		CatalogName:   strings.TrimSpace(catalogName),
		APIVersion:    IndexAPIVersion,
		Version:       strings.TrimSpace(version),
		Categories:    categories,
		Packs:         entries,
	}
}

// ParseIndex unmarshals an index.json payload and validates its schemaVersion.
func ParseIndex(raw []byte) (*Index, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("catalog: empty index.json")
	}
	var idx Index
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("catalog: parse index.json: %w", err)
	}
	if idx.SchemaVersion == "" {
		idx.SchemaVersion = IndexSchemaVersion
	}
	if idx.SchemaVersion != IndexSchemaVersion {
		return nil, fmt.Errorf("catalog: unsupported index schemaVersion %q (expected %q)", idx.SchemaVersion, IndexSchemaVersion)
	}
	return &idx, nil
}

// MarshalIndex serializes an Index into indented canonical JSON with trailing newline.
func MarshalIndex(idx *Index) ([]byte, error) {
	if idx == nil {
		return nil, errors.New("catalog: nil index")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(idx); err != nil {
		return nil, fmt.Errorf("catalog: marshal index.json: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteIndexFile scans a catalog root directory, builds index.json, and writes it atomically.
func WriteIndexFile(root, catalogName, version string) (*Index, error) {
	bundles, _, err := LoadCatalogDir(root)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(catalogName) == "" {
		catalogName = filepath.Base(filepath.Clean(root))
	}
	idx := BuildIndex(catalogName, version, bundles)
	raw, err := MarshalIndex(idx)
	if err != nil {
		return nil, err
	}
	outPath := filepath.Join(filepath.Clean(root), "index.json")
	if err := writeFileAtomic(outPath, raw, 0o600); err != nil {
		return nil, fmt.Errorf("catalog: write %s: %w", outPath, err)
	}
	return idx, nil
}

func sortBundles(bundles []*PackBundle) {
	sort.Slice(bundles, func(i, j int) bool {
		if bundles[i] == nil || bundles[j] == nil {
			return bundles[i] != nil
		}
		return bundles[i].Pack.ID() < bundles[j].Pack.ID()
	})
}

func sortIndexEntries(entries []IndexEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Category != entries[j].Category {
			return categoryOrder(entries[i].Category) < categoryOrder(entries[j].Category)
		}
		return entries[i].Name < entries[j].Name
	})
}

func categoryOrder(c Category) int {
	switch c {
	case CategoryPlaybooks:
		return 0
	case CategoryConnectors:
		return 1
	case CategorySignatures:
		return 2
	case CategoryValidators:
		return 3
	default:
		return 99
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) (retErr error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".faber-catalog-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			if rmErr := os.Remove(tmpName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && retErr == nil {
				retErr = rmErr
			}
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Chmod(perm); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
