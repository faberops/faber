package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// Reject trailing YAML documents in pack.yaml.
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("catalog: unexpected extra document in pack.yaml: %w", err)
	} else if err == nil {
		return nil, errors.New("catalog: pack.yaml must contain exactly one YAML document")
	}
	return &pack, nil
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

// LoadPackDir reads a single catalog pack directory containing pack.yaml,
// template.yaml, optional README.md, and optional evals/*.yaml fixtures.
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

	templatePath := filepath.Join(cleanDir, "template.yaml")
	// #nosec G304 -- template.yaml sits directly inside caller-supplied pack directory
	templateRaw, err := os.ReadFile(templatePath)
	if err != nil {
		return nil, fmt.Errorf("catalog: read %s: %w", templatePath, err)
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

	bundle := &PackBundle{
		Pack:         *pack,
		TemplateYAML: string(templateRaw),
		ReadmeMD:     readme,
		Evals:        evals,
		Path:         pack.ID(),
	}
	bundle.Digest = ComputePackDigest(bundle)
	return bundle, nil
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

// LoadCatalogDir loads all packs from inputs/, tools/, outputs/, and recipes/
// under root and returns the sorted bundles together with a generated Index.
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
			bundle, err := LoadPackDir(packDir)
			if err != nil {
				return nil, nil, err
			}
			bundle.Path = string(cat) + "/" + entry.Name()
			id := bundle.Pack.ID()
			if prev, exists := seen[id]; exists {
				return nil, nil, fmt.Errorf("catalog: duplicate pack ID %q in %s and %s", id, prev, packDir)
			}
			seen[id] = packDir
			bundles = append(bundles, bundle)
		}
	}

	sortBundles(bundles)
	idx := BuildIndex(filepath.Base(cleanRoot), "", bundles)
	return bundles, idx, nil
}

// ComputePackDigest computes a deterministic sha256 content digest for a PackBundle.
func ComputePackDigest(bundle *PackBundle) string {
	if bundle == nil {
		return ""
	}
	var payload []byte
	appendFramed := func(label, body string) {
		payload = fmt.Appendf(payload, "%s:%d\n%s\n", label, len(body), body)
	}

	packBytes, err := MarshalPack(bundle.Pack)
	if err == nil {
		appendFramed("pack.yaml", string(packBytes))
	} else {
		appendFramed("pack.id", bundle.Pack.ID()+"@"+bundle.Pack.Metadata.Version)
	}
	appendFramed("template.yaml", bundle.TemplateYAML)
	if bundle.ReadmeMD != "" {
		appendFramed("README.md", bundle.ReadmeMD)
	}
	if len(bundle.Evals) > 0 {
		names := make([]string, 0, len(bundle.Evals))
		for name := range bundle.Evals {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			appendFramed("evals/"+name, bundle.Evals[name])
		}
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// BuildIndex constructs a deterministically ordered Index from loaded PackBundles.
func BuildIndex(catalogName, version string, bundles []*PackBundle) *Index {
	sorted := make([]*PackBundle, len(bundles))
	copy(sorted, bundles)
	sortBundles(sorted)

	entries := make([]IndexEntry, 0, len(sorted))
	for _, b := range sorted {
		if b == nil {
			continue
		}
		if b.Digest == "" {
			b.Digest = ComputePackDigest(b)
		}
		entries = append(entries, IndexEntryFromBundle(b))
	}
	return &Index{
		SchemaVersion: IndexSchemaVersion,
		GeneratedAt:   time.Now().UTC().Truncate(time.Second),
		CatalogName:   strings.TrimSpace(catalogName),
		Version:       strings.TrimSpace(version),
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
		return nil, fmt.Errorf("catalog: unsupported index schemaVersion %q", idx.SchemaVersion)
	}
	return &idx, nil
}

// MarshalIndex serializes an Index into indented canonical JSON with trailing newline.
func MarshalIndex(idx *Index) ([]byte, error) {
	if idx == nil {
		return nil, errors.New("catalog: nil index")
	}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("catalog: marshal index.json: %w", err)
	}
	return append(raw, '\n'), nil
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
		if bundles[i].Pack.Metadata.Category != bundles[j].Pack.Metadata.Category {
			return categoryOrder(bundles[i].Pack.Metadata.Category) < categoryOrder(bundles[j].Pack.Metadata.Category)
		}
		return bundles[i].Pack.Metadata.Name < bundles[j].Pack.Metadata.Name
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
	case CategoryRecipes:
		return 0
	case CategoryInputs:
		return 1
	case CategoryTools:
		return 2
	case CategoryOutputs:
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
