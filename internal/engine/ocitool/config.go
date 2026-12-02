package ocitool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const labelOCIImageSource = "org.opencontainers.image.source"

// FetchImageConfigRequest specifies parameters for reading an OCI image config blob.
type FetchImageConfigRequest struct {
	// Reference is the full image reference (registry/repo:tag or registry/repo@sha256:...).
	Reference string `json:"reference"`
	// OS optionally prefers a specific platform OS when Reference resolves to an image index (defaults to "linux").
	OS string `json:"os,omitempty"`
	// Architecture optionally prefers a specific platform architecture (defaults to "amd64").
	Architecture string `json:"architecture,omitempty"`
}

// ImageConfigResult holds the structured runtime configuration and metadata of an OCI image.
type ImageConfigResult struct {
	Registry       string            `json:"registry"`
	Repository     string            `json:"repository"`
	Reference      string            `json:"reference"`
	ManifestDigest string            `json:"manifestDigest"`
	ConfigDigest   string            `json:"configDigest,omitempty"`
	Env            []string          `json:"env,omitempty"`
	Cmd            []string          `json:"cmd,omitempty"`
	Entrypoint     []string          `json:"entrypoint,omitempty"`
	ExposedPorts   []string          `json:"exposedPorts,omitempty"`
	User           string            `json:"user,omitempty"`
	Volumes        []string          `json:"volumes,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty"`
	SourceURL      string            `json:"sourceUrl,omitempty"`
	Created        time.Time         `json:"created,omitempty"`
}

type imageManifestWithConfig struct {
	MediaType   string            `json:"mediaType"`
	Annotations map[string]string `json:"annotations"`
	Config      *struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	} `json:"config"`
	Manifests []struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations"`
		Platform    *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		} `json:"platform"`
	} `json:"manifests"`
}

type ociImageConfigBlob struct {
	Created string `json:"created"`
	Config  struct {
		Env          []string            `json:"Env"`
		Cmd          []string            `json:"Cmd"`
		Entrypoint   []string            `json:"Entrypoint"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		User         string              `json:"User"`
		Volumes      map[string]struct{} `json:"Volumes"`
		Labels       map[string]string   `json:"Labels"`
	} `json:"config"`
}

// FetchImageConfig fetches an OCI image manifest and its config blob read-only under
// the same allowlist, auth, bounded-body, and SSRF controls as ListTags and ResolveDigest.
func (c *Client) FetchImageConfig(ctx context.Context, req FetchImageConfigRequest) (ImageConfigResult, error) {
	if ctx == nil {
		return ImageConfigResult{}, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	registry, repo, ref, err := parseImageReference(req.Reference)
	if err != nil {
		return ImageConfigResult{}, err
	}
	if err := c.checkAllowed(registry); err != nil {
		return ImageConfigResult{}, err
	}

	preferredOS := strings.ToLower(strings.TrimSpace(req.OS))
	if preferredOS == "" {
		preferredOS = "linux"
	}
	preferredArch := strings.ToLower(strings.TrimSpace(req.Architecture))
	if preferredArch == "" {
		preferredArch = "amd64"
	}

	creds := c.credentials[registry]
	manifest, manifestDigest, err := c.getManifestDocument(ctx, registry, repo, ref, creds)
	if err != nil {
		return ImageConfigResult{}, err
	}

	annotations := copyStringMap(manifest.Annotations)

	// If the reference resolved to an OCI image index / manifest list, resolve the best platform manifest.
	if (isIndexMediaType(manifest.MediaType) || len(manifest.Manifests) > 0) && (manifest.Config == nil || manifest.Config.Digest == "") {
		childDigest := selectPlatformManifestDigest(manifest, preferredOS, preferredArch)
		if childDigest == "" {
			return ImageConfigResult{
				Registry:       registry,
				Repository:     repo,
				Reference:      ref,
				ManifestDigest: manifestDigest,
				Annotations:    annotations,
				SourceURL:      strings.TrimSpace(annotations[labelOCIImageSource]),
			}, nil
		}
		childManifest, _, err := c.getManifestDocument(ctx, registry, repo, childDigest, creds)
		if err != nil {
			return ImageConfigResult{}, err
		}
		for k, v := range childManifest.Annotations {
			if annotations == nil {
				annotations = make(map[string]string)
			}
			if _, exists := annotations[k]; !exists {
				annotations[k] = v
			}
		}
		manifest = childManifest
	}

	res := ImageConfigResult{
		Registry:       registry,
		Repository:     repo,
		Reference:      ref,
		ManifestDigest: manifestDigest,
		Annotations:    annotations,
		SourceURL:      strings.TrimSpace(annotations[labelOCIImageSource]),
	}

	if manifest.Config == nil || strings.TrimSpace(manifest.Config.Digest) == "" {
		return res, nil
	}
	cfgDigest := strings.TrimSpace(manifest.Config.Digest)
	res.ConfigDigest = cfgDigest

	blobURL := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", c.scheme(), registry, repo, url.PathEscape(cfgDigest))
	status, _, body, err := c.doRegistryRequest(ctx, http.MethodGet, blobURL, "application/vnd.oci.image.config.v1+json, application/vnd.docker.container.image.v1+json, application/json", creds)
	if err != nil {
		return ImageConfigResult{}, err
	}
	if status == http.StatusNotFound {
		return ImageConfigResult{}, fmt.Errorf("%w: config blob %s for %s/%s", ErrNotFound, cfgDigest, registry, repo)
	}
	if status != http.StatusOK {
		return ImageConfigResult{}, fmt.Errorf("ocitool: fetch config blob %s/%s returned HTTP %d", registry, repo, status)
	}

	var blob ociImageConfigBlob
	if err := json.Unmarshal(body, &blob); err != nil {
		return ImageConfigResult{}, fmt.Errorf("ocitool: decode config blob for %s/%s: %w", registry, repo, err)
	}

	res.Env = append([]string(nil), blob.Config.Env...)
	res.Cmd = append([]string(nil), blob.Config.Cmd...)
	res.Entrypoint = append([]string(nil), blob.Config.Entrypoint...)
	res.User = strings.TrimSpace(blob.Config.User)
	res.ExposedPorts = sortedMapKeys(blob.Config.ExposedPorts)
	res.Volumes = sortedMapKeys(blob.Config.Volumes)
	res.Labels = copyStringMap(blob.Config.Labels)
	if src := strings.TrimSpace(res.Labels[labelOCIImageSource]); src != "" {
		res.SourceURL = src
	}
	if ts := strings.TrimSpace(blob.Created); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			res.Created = parsed.UTC()
		} else if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			res.Created = parsed.UTC()
		}
	}
	return res, nil
}

func (c *Client) getManifestDocument(
	ctx context.Context,
	registry, repo, ref string,
	creds RegistryCredentials,
) (imageManifestWithConfig, string, error) {
	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", c.scheme(), registry, repo, url.PathEscape(ref))
	status, headers, body, err := c.doRegistryRequest(ctx, http.MethodGet, manifestURL, manifestAcceptHeader, creds)
	if err != nil {
		return imageManifestWithConfig{}, "", err
	}
	if status == http.StatusNotFound {
		return imageManifestWithConfig{}, "", fmt.Errorf("%w: %s/%s:%s", ErrNotFound, registry, repo, ref)
	}
	if status != http.StatusOK {
		return imageManifestWithConfig{}, "", fmt.Errorf("ocitool: fetch manifest %s/%s returned HTTP %d", registry, repo, status)
	}
	digest := strings.TrimSpace(headers.Get("Docker-Content-Digest"))
	if digest == "" {
		sum := sha256.Sum256(body)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	var doc imageManifestWithConfig
	if err := json.Unmarshal(body, &doc); err != nil {
		return imageManifestWithConfig{}, "", fmt.Errorf("ocitool: decode manifest for %s/%s: %w", registry, repo, err)
	}
	if doc.MediaType == "" {
		doc.MediaType = parseMediaType(headers.Get("Content-Type"))
	}
	return doc, digest, nil
}

func selectPlatformManifestDigest(doc imageManifestWithConfig, preferredOS, preferredArch string) string {
	var fallbackARM64, fallbackAny string
	for _, m := range doc.Manifests {
		dig := strings.TrimSpace(m.Digest)
		if dig == "" {
			continue
		}
		if m.Platform == nil {
			if fallbackAny == "" {
				fallbackAny = dig
			}
			continue
		}
		osName := strings.ToLower(strings.TrimSpace(m.Platform.OS))
		arch := strings.ToLower(strings.TrimSpace(m.Platform.Architecture))
		if osName == "unknown" && arch == "unknown" {
			continue
		}
		if osName == preferredOS && arch == preferredArch {
			return dig
		}
		if fallbackARM64 == "" && osName == preferredOS && arch == "arm64" {
			fallbackARM64 = dig
		}
		if fallbackAny == "" {
			fallbackAny = dig
		}
	}
	if fallbackARM64 != "" {
		return fallbackARM64
	}
	return fallbackAny
}

func sortedMapKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func copyStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
