package core

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sockerless/api"
)

// registryConfig holds parsed image reference components.
type registryConfig struct {
	Registry   string // e.g. "registry-1.docker.io"
	Repository string // e.g. "library/alpine"
	Tag        string // e.g. "latest"; empty when the reference names only a digest
	Digest     string // e.g. "sha256:…" when the reference names one
	Endpoint   string // optional endpoint override for this registry
	// Arch is the linux/<arch> manifest to select from a multi-arch
	// manifest list. Empty ⇒ amd64 (the default sockerless backend
	// architecture). Set from SOCKERLESS_WORKLOAD_ARCH so a backend whose
	// workloads run on a non-amd64 host (e.g. the local sims on Apple
	// Silicon, or Graviton ECS) selects the matching manifest — otherwise
	// an arch-specific image (e.g. the gitlab-runner-helper `arm64-…` tag,
	// which is arm64-only) has no amd64 entry and the pull fails.
	Arch string
}

// workloadArch returns the linux manifest architecture sockerless workloads
// run as: SOCKERLESS_WORKLOAD_ARCH (normalized), default "amd64". Backends
// whose workloads run on a non-amd64 host set this so image manifest
// selection matches the runtime.
func workloadArch() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SOCKERLESS_WORKLOAD_ARCH"))) {
	case "arm64", "aarch64":
		return "arm64"
	case "amd64", "x86_64", "x86-64":
		return "amd64"
	default:
		return "amd64"
	}
}

// ImageMetadataResult holds all metadata fetched from a Docker v2 / OCI registry.
// This replaces the old FetchImageConfig which only returned ContainerConfig.
type ImageMetadataResult struct {
	Config           *api.ContainerConfig // Cmd, Entrypoint, Env, WorkingDir, Labels, etc.
	ConfigDigest     string               // Real config blob digest (e.g. "sha256:abc...")
	ManifestDigest   string               // Manifest digest (e.g. "sha256:def...")
	LayerDigests     []string             // diff_ids from config blob rootfs (uncompressed digests)
	LayerBlobDigests []string             // Compressed-blob digests from manifest (parallel to LayerDigests)
	LayerMediaTypes  []string             // Manifest layer media types (parallel)
	LayerSizes       []int64              // Layer sizes from manifest (parallel)
	TotalSize        int64                // Sum of all layer sizes + config size
	History          []ImageHistoryItem   // Build history from config blob
	Architecture     string               // e.g. "amd64"
	OS               string               // e.g. "linux"
	Author           string
	Created          string // RFC3339
	// Token is the bearer the registry handed back during the metadata
	// fetch — reused by callers that need to fetch blobs from the same
	// registry so we don't re-hit the token endpoint (Docker Hub will
	// return 400 on the second call within a short window). Not
	// serialised; populated only on a freshly-fetched result.
	Token string `json:"-"`
	// RegistryConfig records the parsed registry / repo / tag so the
	// caller can reuse them for blob fetches without re-parsing.
	RegistryConfig registryConfig `json:"-"`
}

// ImageHistoryItem represents a single build step from the image config.
type ImageHistoryItem struct {
	CreatedBy  string
	Created    string // RFC3339
	EmptyLayer bool
	Comment    string
}

// imageMetadataCache is an in-memory cache for fetched image metadata.
var imageMetadataCache = struct {
	sync.RWMutex
	m map[string]*ImageMetadataResult
}{m: make(map[string]*ImageMetadataResult)}

// FetchImageMetadata fetches rich image metadata from a Docker v2 registry.
// Any registry error is returned to the caller — no placeholder fallback.
func FetchImageMetadata(ref string, basicAuth ...string) (*ImageMetadataResult, error) {
	return FetchImageMetadataWithEndpoint(ref, "", basicAuth...)
}

// FetchImageMetadataWithEndpoint fetches image metadata from ref, optionally
// routing registry HTTP requests through endpoint. The image ref remains the
// cloud registry ref; endpoint only changes the network destination.
func FetchImageMetadataWithEndpoint(ref string, endpoint string, basicAuth ...string) (*ImageMetadataResult, error) {
	// Guard against empty reference (causes 401 from registry)
	if ref == "" {
		return nil, nil
	}

	// Check cache
	cacheKey := ref
	if endpoint != "" {
		cacheKey = endpoint + "|" + ref
	}
	imageMetadataCache.RLock()
	if meta, ok := imageMetadataCache.m[cacheKey]; ok {
		imageMetadataCache.RUnlock()
		return meta, nil
	}
	imageMetadataCache.RUnlock()

	rc := parseImageRef(ref)
	rc.Endpoint = endpoint

	auth := ""
	if len(basicAuth) > 0 {
		auth = basicAuth[0]
	}

	meta, err := fetchMetadataFromRegistry(rc, auth)
	if err != nil {
		return nil, fmt.Errorf("fetch image metadata for %q: %w", ref, err)
	}

	// Cache the result
	imageMetadataCache.Lock()
	imageMetadataCache.m[cacheKey] = meta
	imageMetadataCache.Unlock()

	return meta, nil
}

// FetchImageConfig fetches the real image config from a Docker v2 registry.
// Wrapper around FetchImageMetadata for backward compatibility.
func FetchImageConfig(ref string, basicAuth ...string) (*api.ContainerConfig, error) {
	meta, err := FetchImageMetadata(ref, basicAuth...)
	if meta != nil {
		return meta.Config, err
	}
	return nil, err
}

// manifestReference is the tag or digest the image's manifest is fetched
// by: the digest when the reference names one, since Docker resolves
// `name:tag@digest` by the digest alone.
func (rc registryConfig) manifestReference() string {
	if rc.Digest != "" {
		return rc.Digest
	}
	return rc.Tag
}

// parseImageRef parses a Docker image reference into registry, repository,
// tag and digest. A reference with neither a tag nor a digest names latest.
func parseImageRef(ref string) registryConfig {
	ref, tag, digest := SplitImageReference(ref)
	if tag == "" && digest == "" {
		tag = "latest"
	}

	// Determine registry and repository
	registry := "registry-1.docker.io"
	repo := ref

	// Check if the first component looks like a registry (has a dot or colon)
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && (strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":")) {
		registry = parts[0]
		repo = parts[1]
		// Docker Hub special case: docker.io → registry-1.docker.io
		if registry == "docker.io" {
			registry = "registry-1.docker.io"
		}
	} else if len(parts) == 1 {
		// Simple name like "alpine" → library/alpine
		repo = "library/" + ref
	}
	// else: user/repo format (e.g. "myuser/myimage"), defaults to Docker Hub.
	// repo stays as-is.

	return registryConfig{
		Registry:   registry,
		Repository: repo,
		Tag:        tag,
		Digest:     digest,
		Arch:       workloadArch(),
	}
}

// registryClient is an HTTP client with timeouts for registry requests.
var registryClient = &http.Client{
	Timeout: 15 * time.Second,
}

// fetchMetadataFromRegistry fetches rich image metadata from a v2 registry.
// The returned `ImageMetadataResult` exposes the auth token + parsed
// registry config so a caller that needs to fetch blobs (e.g.
// `BaseServer.ImagePull`'s post-pull layer cache) can reuse the same
// auth context — re-hitting the token endpoint within a short window
// trips rate limits on Docker Hub (returns 400).
func fetchMetadataFromRegistry(rc registryConfig, basicAuth string) (*ImageMetadataResult, error) {
	// Step 1: Get auth token
	token, err := getRegistryToken(rc, basicAuth)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	// Step 2: Get manifest info (config digest, layer digests/sizes, manifest digest)
	minfo, err := getManifestInfo(rc, token)
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}

	// Step 3: Get config blob (full OCI config with rootfs, history, etc.)
	ociCfg, err := getFullConfigBlob(rc, token, minfo.configDigest)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	cfg := &api.ContainerConfig{
		Env:          ociCfg.Config.Env,
		Cmd:          ociCfg.Config.Cmd,
		Entrypoint:   ociCfg.Config.Entrypoint,
		WorkingDir:   ociCfg.Config.WorkingDir,
		User:         ociCfg.Config.User,
		Labels:       ociCfg.Config.Labels,
		ExposedPorts: ociCfg.Config.ExposedPorts,
	}
	if cfg.Labels == nil {
		cfg.Labels = make(map[string]string)
	}

	// Build history items
	var history []ImageHistoryItem
	for _, h := range ociCfg.History {
		history = append(history, ImageHistoryItem(h))
	}

	// Calculate total size from manifest layers
	var totalSize int64
	for _, ls := range minfo.layerSizes {
		totalSize += ls
	}
	totalSize += minfo.configSize

	return &ImageMetadataResult{
		Config:           cfg,
		ConfigDigest:     minfo.configDigest,
		ManifestDigest:   minfo.manifestDigest,
		LayerDigests:     ociCfg.RootFS.DiffIDs,
		LayerBlobDigests: minfo.layerDigests,
		LayerMediaTypes:  minfo.layerMediaTypes,
		LayerSizes:       minfo.layerSizes,
		TotalSize:        totalSize,
		History:          history,
		Architecture:     ociCfg.Architecture,
		OS:               ociCfg.OS,
		Author:           ociCfg.Author,
		Created:          ociCfg.Created,
		Token:            token,
		RegistryConfig:   rc,
	}, nil
}

// tokenResponse is the response from a Docker registry auth endpoint.
type tokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

// getRegistryToken gets an auth token for the given registry/repo.
// If basicAuth is non-empty, it is sent as Basic auth on the token exchange.
//
// For registries that use HTTP Basic auth directly on the registry
// API (notably AWS ECR — `*.dkr.ecr.*.amazonaws.com`), the caller
// passes the pre-computed Basic auth string and we short-circuit the
// Bearer token-exchange flow: the caller's auth IS the registry-level
// credential, no token server is involved.
func getRegistryToken(rc registryConfig, basicAuth string) (string, error) {
	if isBasicAuthRegistry(rc.Registry) && basicAuth != "" {
		// Basic-auth-direct mode: prefix the returned token with
		// `basic:` so downstream HTTP requests can pass it as the full
		// Authorization header verbatim via `setRegistryAuth`.
		return "basic:" + basicAuth, nil
	}

	// A cloud AuthProvider that has already minted the registry's own Bearer
	// credential hands it over with its scheme prefix — Google Artifact
	// Registry's OAuth2 access token, which the registry accepts directly, and
	// Azure Container Registry's access token, which its token service has
	// already issued for the scope this operation needs. Either is the
	// credential the registry wants; strip the prefix because setRegistryAuth
	// re-adds it. Without this, the standard Bearer-exchange path re-issues
	// the token wrapped as `Basic <base64-of-Bearer-…>`, which every one of
	// those token endpoints rejects with 401.
	if token, ok := strings.CutPrefix(basicAuth, "Bearer "); ok {
		return token, nil
	}

	// Try to access the manifests endpoint first to discover auth
	manifestURL := registryURL(rc, "manifests", rc.manifestReference())
	discover, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		return "", err
	}
	SetOCIHost(discover, rc.Registry)
	discover.Header.Set("Accept", strings.Join(imageManifestMediaTypes, ", "))
	resp, err := registryClient.Do(discover)
	if err != nil {
		return "", err
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		// No auth required
		return "", nil
	}

	if resp.StatusCode != http.StatusUnauthorized {
		return "", fmt.Errorf("unexpected status %d from registry", resp.StatusCode)
	}

	// Parse Www-Authenticate header
	authHeader := resp.Header.Get("Www-Authenticate")
	if authHeader == "" {
		return "", fmt.Errorf("no Www-Authenticate header in 401 response")
	}

	// A registry that challenges with Basic takes the credential directly on
	// every request; there is no token service to exchange it at.
	if scheme, _, _ := strings.Cut(authHeader, " "); strings.EqualFold(scheme, "Basic") {
		if basicAuth == "" {
			return "", fmt.Errorf("registry %s requires basic authentication and no credential was supplied", rc.Registry)
		}
		return "basic:" + basicAuth, nil
	}

	realm, params := parseWWWAuthenticate(authHeader)
	if realm == "" {
		return "", fmt.Errorf("no realm in Www-Authenticate header")
	}

	// Build token request
	tokenURL, err := url.Parse(realm)
	if err != nil {
		return "", fmt.Errorf("invalid realm URL: %w", err)
	}
	q := tokenURL.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	tokenURL.RawQuery = q.Encode()

	req, err := http.NewRequest("GET", tokenURL.String(), nil)
	if err != nil {
		return "", err
	}
	if basicAuth != "" {
		req.Header.Set("Authorization", "Basic "+basicAuth)
	}

	resp, err = registryClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return "", err
	}

	if tr.Token != "" {
		return tr.Token, nil
	}
	return tr.AccessToken, nil
}

// isBasicAuthRegistry reports whether the given registry hostname uses
// HTTP Basic auth directly on the registry API (skipping the Bearer
// token-exchange flow most registries use). AWS ECR is the canonical
// example: callers obtain a pre-signed Basic-auth string via
// `aws ecr get-authorization-token` and use it as the Authorization
// header on every registry API call. Recognising the pattern lets
// `getRegistryToken` short-circuit the Bearer dance.
func isBasicAuthRegistry(registry string) bool {
	// AWS ECR: *.dkr.ecr.*.amazonaws.com
	return strings.HasSuffix(registry, ".amazonaws.com") && strings.Contains(registry, ".dkr.ecr.")
}

// setRegistryAuth attaches the appropriate Authorization header to a
// registry HTTP request. Empty token = anonymous. A token prefixed
// with `basic:` is treated as a pre-formed Basic-auth credential
// (used for AWS ECR and any other registry that uses HTTP Basic auth
// directly on the registry API). All other tokens are treated as
// Bearer tokens (the standard Docker Registry HTTP API V2 auth).
func setRegistryAuth(req *http.Request, token string) {
	if token == "" {
		return
	}
	if strings.HasPrefix(token, "basic:") {
		req.Header.Set("Authorization", "Basic "+strings.TrimPrefix(token, "basic:"))
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
}

// parseWWWAuthenticate parses a Bearer Www-Authenticate header.
// Example: Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/alpine:pull"
func parseWWWAuthenticate(header string) (realm string, params map[string]string) {
	params = make(map[string]string)

	header = strings.TrimPrefix(header, "Bearer ")
	header = strings.TrimPrefix(header, "bearer ")

	// Split on commas, but respect quoted strings
	for _, part := range splitAuthParams(header) {
		part = strings.TrimSpace(part)
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(part[:eq])
		val := strings.TrimSpace(part[eq+1:])
		val = strings.Trim(val, "\"")

		if key == "realm" {
			realm = val
		} else {
			params[key] = val
		}
	}
	return
}

// splitAuthParams splits a Bearer auth header value on commas,
// respecting quoted strings.
func splitAuthParams(s string) []string {
	var parts []string
	var current strings.Builder
	inQuote := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '"' {
			inQuote = !inQuote
			current.WriteByte(ch)
		} else if ch == ',' && !inQuote {
			parts = append(parts, current.String())
			current.Reset()
		} else {
			current.WriteByte(ch)
		}
	}
	if current.Len() > 0 {
		parts = append(parts, current.String())
	}
	return parts
}

// manifestList represents a Docker manifest list or OCI image index.
type manifestList struct {
	MediaType string             `json:"mediaType"`
	Manifests []manifestListItem `json:"manifests"`
}

type manifestListItem struct {
	MediaType string           `json:"mediaType"`
	Digest    string           `json:"digest"`
	Platform  manifestPlatform `json:"platform"`
}

type manifestPlatform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
}

// singleManifest represents a Docker v2 or OCI image manifest.
type singleManifest struct {
	MediaType string          `json:"mediaType"`
	Config    manifestConfig  `json:"config"`
	Layers    []manifestLayer `json:"layers"`
}

type manifestConfig struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type manifestLayer struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// ociImageConfig represents the OCI/Docker image config blob.
type ociImageConfig struct {
	Architecture string             `json:"architecture"`
	OS           string             `json:"os"`
	Author       string             `json:"author"`
	Created      string             `json:"created"`
	Config       ociContainerConfig `json:"config"`
	RootFS       ociRootFS          `json:"rootfs"`
	History      []ociHistoryItem   `json:"history"`
}

type ociContainerConfig struct {
	Env          []string            `json:"Env"`
	Cmd          []string            `json:"Cmd"`
	Entrypoint   []string            `json:"Entrypoint"`
	WorkingDir   string              `json:"WorkingDir"`
	User         string              `json:"User"`
	Labels       map[string]string   `json:"Labels"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts"`
}

type ociRootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type ociHistoryItem struct {
	CreatedBy  string `json:"created_by"`
	Created    string `json:"created"`
	EmptyLayer bool   `json:"empty_layer"`
	Comment    string `json:"comment"`
}

// manifestInfo holds the parsed manifest data.
type manifestInfo struct {
	configDigest    string
	configSize      int64
	manifestDigest  string
	layerSizes      []int64
	layerDigests    []string // compressed-blob digests, parallel to layerSizes
	layerMediaTypes []string // media types, parallel to layerSizes
}

// selectPlatformManifest picks the digest of the linux manifest matching
// wantArch (default amd64) from a manifest list, falling back to amd64 when
// the target arch is absent. Returns ("", available-platforms) when neither
// is present so the caller can fail with a clear, listing error. Splitting
// this out keeps the arch-selection policy unit-testable without a registry.
func selectPlatformManifest(manifests []manifestListItem, wantArch string) (digest string, available []string) {
	if wantArch == "" {
		wantArch = "amd64"
	}
	pick := func(arch string) string {
		for _, m := range manifests {
			if m.Platform.OS == "linux" && m.Platform.Architecture == arch {
				return m.Digest
			}
		}
		return ""
	}
	digest = pick(wantArch)
	if digest == "" && wantArch != "amd64" {
		digest = pick("amd64")
	}
	available = make([]string, 0, len(manifests))
	for _, m := range manifests {
		available = append(available, fmt.Sprintf("%s/%s", m.Platform.OS, m.Platform.Architecture))
	}
	return digest, available
}

var imageManifestMediaTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

// getManifestInfo resolves the image manifest to get config digest, layer info,
// and manifest digest.
func getManifestInfo(rc registryConfig, token string) (*manifestInfo, error) {
	manifestURL := registryURL(rc, "manifests", rc.manifestReference())
	body, mediaType, err := registryGet(manifestURL, rc.Registry, token, imageManifestMediaTypes)
	if err != nil {
		return nil, err
	}

	// Check if this is a manifest list
	if strings.Contains(mediaType, "manifest.list") || strings.Contains(mediaType, "image.index") {
		var ml manifestList
		if err := json.Unmarshal(body, &ml); err != nil {
			return nil, fmt.Errorf("decode manifest list: %w", err)
		}

		// Select the linux manifest matching the configured workload
		// architecture (rc.Arch; default amd64). Picking the wrong
		// platform silently mismatches the runtime and produces confusing
		// `exec format error` crashes — so we select deliberately and, if
		// the target arch is absent, fall back to amd64 before failing
		// with a clear error listing what was available. The previous
		// hardcoded-amd64 selection rejected arch-specific images (e.g.
		// the gitlab-runner-helper `arm64-…` tag, arm64-only) on arm64
		// hosts where the workload actually runs arm64.
		digest, available := selectPlatformManifest(ml.Manifests, rc.Arch)
		if digest == "" {
			wantArch := rc.Arch
			if wantArch == "" {
				wantArch = "amd64"
			}
			return nil, fmt.Errorf("manifest list has no linux/%s (or linux/amd64) entry; available platforms: %s", wantArch, strings.Join(available, ", "))
		}

		// Fetch the platform-specific manifest
		platformURL := registryURL(rc, "manifests", digest)
		body, _, err = registryGet(platformURL, rc.Registry, token, []string{
			"application/vnd.oci.image.manifest.v1+json",
			"application/vnd.docker.distribution.manifest.v2+json",
		})
		if err != nil {
			return nil, fmt.Errorf("fetch platform manifest: %w", err)
		}
	}

	// Compute manifest digest from the body
	manifestHash := sha256.Sum256(body)
	manifestDigest := fmt.Sprintf("sha256:%x", manifestHash)

	// Parse single manifest
	var sm singleManifest
	if err := json.Unmarshal(body, &sm); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}

	if sm.Config.Digest == "" {
		return nil, fmt.Errorf("no config digest in manifest")
	}

	// Extract layer info from manifest (compressed digests, sizes, media types)
	layerSizes := make([]int64, len(sm.Layers))
	layerDigests := make([]string, len(sm.Layers))
	layerMediaTypes := make([]string, len(sm.Layers))
	for i, l := range sm.Layers {
		layerSizes[i] = l.Size
		layerDigests[i] = l.Digest
		layerMediaTypes[i] = l.MediaType
	}

	return &manifestInfo{
		configDigest:    sm.Config.Digest,
		configSize:      sm.Config.Size,
		manifestDigest:  manifestDigest,
		layerSizes:      layerSizes,
		layerDigests:    layerDigests,
		layerMediaTypes: layerMediaTypes,
	}, nil
}

// FetchLayerBlob fetches a layer blob from the source registry using
// the given compressed-blob digest. Returns the raw bytes — caller must
// hold them in memory or stream through. Used by ImagePush to mirror a
// registry-pulled image to a different registry without requiring the
// blob to be cached locally first.
func FetchLayerBlob(rc registryConfig, token, digest string) ([]byte, error) {
	url := registryURL(rc, "blobs", digest)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create blob request: %w", err)
	}
	SetOCIHost(req, rc.Registry)
	if token != "" {
		setRegistryAuth(req, token)
	}
	req.Header.Set("Accept", "application/vnd.docker.image.rootfs.diff.tar.gzip, application/vnd.oci.image.layer.v1.tar+gzip, */*")
	resp, err := registryClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch blob %s: %w", digest, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("fetch blob %s: HTTP %d: %s", digest, resp.StatusCode, string(body))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", digest, err)
	}
	gotDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	if gotDigest != digest {
		return nil, fmt.Errorf("blob digest mismatch for %s: got %s", digest, gotDigest)
	}
	return body, nil
}

// getFullConfigBlob fetches and parses the full OCI image config blob.
func getFullConfigBlob(rc registryConfig, token, digest string) (*ociImageConfig, error) {
	blobURL := registryURL(rc, "blobs", digest)

	body, _, err := registryGet(blobURL, rc.Registry, token, nil)
	if err != nil {
		return nil, err
	}

	var ociCfg ociImageConfig
	if err := json.Unmarshal(body, &ociCfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	return &ociCfg, nil
}

func registryURL(rc registryConfig, kind, reference string) string {
	base := strings.TrimRight(rc.Endpoint, "/")
	if base == "" {
		base = "https://" + rc.Registry
	}
	return fmt.Sprintf("%s/v2/%s/%s/%s", base, rc.Repository, kind, reference)
}

// registryGet performs an authenticated GET request to a registry endpoint.
// `registry` names the registry the request addresses, which stays in the Host
// header even when an endpoint coordinate moves where the request is dialed.
func registryGet(url, registry, token string, accept []string) ([]byte, string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, "", err
	}

	SetOCIHost(req, registry)
	if token != "" {
		setRegistryAuth(req, token)
	}

	if len(accept) > 0 {
		req.Header.Set("Accept", strings.Join(accept, ", "))
	}

	resp, err := registryClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("registry returned %d for %s", resp.StatusCode, url)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}

	contentType := resp.Header.Get("Content-Type")
	return body, contentType, nil
}
