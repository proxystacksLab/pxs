package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	configpkg "github.com/proxystacksLab/pxs/internal/config"
)

var (
	updateGitHubAPIBaseURL = "https://api.github.com"
	updateExecutablePath   = os.Executable
	updateHTTPClient       = &http.Client{Timeout: 30 * time.Second}
	updateGOOS             = runtime.GOOS
	updateGOARCH           = runtime.GOARCH
)

type updateCLIOptions struct {
	check   bool
	version string
}

type githubReleaseInfo struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		URL                string `json:"url"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func runUpdate(cfg *configpkg.Config, args []string) int {
	_ = cfg
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println("Usage: pxs update [--check] [--version vX.Y.Z]")
		return 0
	}
	opts, err := parseUpdateArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	if err := performSelfUpdate(opts); err != nil {
		fmt.Fprintf(os.Stderr, "Update failed: %v\n", err)
		return 1
	}
	return 0
}

func parseUpdateArgs(args []string) (updateCLIOptions, error) {
	var opts updateCLIOptions
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--check":
			opts.check = true
		case "--version":
			if i+1 >= len(args) {
				return opts, errors.New("--version requires a value like v1.2.3")
			}
			opts.version = strings.TrimSpace(args[i+1])
			if opts.version == "" {
				return opts, errors.New("--version requires a non-empty value")
			}
			i++
		case "--help", "-h":
			return opts, errors.New("usage: pxs update [--check] [--version vX.Y.Z]")
		default:
			return opts, fmt.Errorf("unknown update argument %q", args[i])
		}
	}
	return opts, nil
}

func performSelfUpdate(opts updateCLIOptions) error {
	repo := strings.TrimSpace(os.Getenv("PXS_REPO"))
	if repo == "" {
		repo = "proxystacksLab/pxs"
	}
	if strings.Count(repo, "/") != 1 {
		return fmt.Errorf("invalid PXS_REPO %q (expected owner/name)", repo)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	release, err := fetchGitHubRelease(ctx, repo, opts.version)
	if err != nil {
		return err
	}
	tag := strings.TrimSpace(release.TagName)
	if tag == "" {
		if opts.version != "" {
			tag = ensureVersionTag(opts.version)
		} else {
			return errors.New("release response did not include tag_name")
		}
	}
	latest := normalizeVersion(tag)
	current := normalizeVersion(configpkg.Version)
	comparison := compareVersions(current, latest)

	if opts.check {
		if comparison < 0 {
			fmt.Printf("Update available: pxs %s -> %s\n", current, latest)
		} else {
			fmt.Printf("pxs is up to date (version %s)\n", current)
		}
		return nil
	}

	explicit := opts.version != ""
	if comparison == 0 {
		fmt.Printf("pxs is already at version %s\n", current)
		return nil
	}
	if comparison > 0 && !explicit {
		fmt.Printf("pxs is up to date (current %s, latest %s)\n", current, latest)
		return nil
	}

	archiveName, archive, err := downloadReleaseArchive(ctx, release, tag)
	if err != nil {
		return err
	}
	binary, err := extractPXSBinary(archive, archiveName)
	if err != nil {
		return err
	}
	target, err := updateExecutablePath()
	if err != nil {
		return fmt.Errorf("resolve current executable: %w", err)
	}
	if target == "" {
		return errors.New("resolve current executable: empty path")
	}
	fmt.Printf("Updating pxs %s -> %s (%s)...\n", current, latest, filepath.Base(target))
	if err := replaceExecutableAtomically(target, binary); err != nil {
		return err
	}
	fmt.Printf("Updated pxs to %s\n", latest)
	return nil
}

func fetchGitHubRelease(ctx context.Context, repo, version string) (*githubReleaseInfo, error) {
	base := strings.TrimRight(updateGitHubAPIBaseURL, "/")
	if base == "" {
		return nil, errors.New("GitHub API base URL is empty")
	}
	endpoint := base + "/repos/" + repo + "/releases/latest"
	if strings.TrimSpace(version) != "" {
		endpoint = base + "/repos/" + repo + "/releases/tags/" + ensureVersionTag(version)
	}
	raw, err := updateAPIRequest(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("resolve release: %w", err)
	}
	var release githubReleaseInfo
	if err := json.Unmarshal(raw, &release); err != nil {
		return nil, fmt.Errorf("decode release response: %w", err)
	}
	return &release, nil
}

func updateAPIRequest(ctx context.Context, rawURL string) ([]byte, error) {
	return updateAPIRequestAccept(ctx, rawURL, "application/vnd.github+json")
}

func updateAPIRequestAccept(ctx context.Context, rawURL, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "pxs/"+configpkg.Version)
	if token := githubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, rawURL, snippet)
	}
	return body, nil
}

func githubToken() string {
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

func downloadReleaseArchive(ctx context.Context, release *githubReleaseInfo, tag string) (string, []byte, error) {
	checksumBytes, err := downloadReleaseAsset(ctx, release, "checksums.txt")
	if err != nil {
		return "", nil, err
	}
	checksums := parseChecksums(string(checksumBytes))
	if len(checksums) == 0 {
		return "", nil, errors.New("checksums.txt did not contain any entries")
	}

	version := normalizeVersion(tag)
	ext := ".tar.gz"
	if updateGOOS == "windows" {
		ext = ".zip"
	}
	candidates := []string{"pxs_" + version + "_" + updateGOOS + "_" + updateGOARCH + ext}
	if trimmedTag := strings.TrimPrefix(tag, "v"); trimmedTag != tag {
		candidates = append(candidates, "pxs_"+tag+"_"+updateGOOS+"_"+updateGOARCH+ext)
	}
	var archiveName, expectedSHA string
	for _, candidate := range candidates {
		if sum, ok := checksums[candidate]; ok {
			archiveName = candidate
			expectedSHA = sum
			break
		}
	}
	if archiveName == "" {
		return "", nil, fmt.Errorf("checksums.txt does not contain an archive for %s/%s (asset version %s)", updateGOOS, updateGOARCH, version)
	}

	archive, err := downloadReleaseAsset(ctx, release, archiveName)
	if err != nil {
		return "", nil, err
	}
	actual := sha256.Sum256(archive)
	if !strings.EqualFold(hex.EncodeToString(actual[:]), expectedSHA) {
		return "", nil, fmt.Errorf("checksum verification failed for %s", archiveName)
	}
	return archiveName, archive, nil
}

func downloadReleaseAsset(ctx context.Context, release *githubReleaseInfo, name string) ([]byte, error) {
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		// Private repositories only serve assets through the authenticated API asset URL
		// (browser_download_url 404s with a bearer token), so prefer it whenever a token is set.
		assetURL := asset.BrowserDownloadURL
		if githubToken() != "" && asset.URL != "" {
			assetURL = asset.URL
		}
		if assetURL == "" {
			assetURL = asset.URL
		}
		if assetURL == "" {
			return nil, fmt.Errorf("release asset %s has no download URL", name)
		}
		resolved, err := resolveUpdateURL(assetURL)
		if err != nil {
			return nil, err
		}
		body, err := updateAPIRequestAccept(ctx, resolved, "application/octet-stream")
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", name, err)
		}
		return body, nil
	}
	return nil, fmt.Errorf("release does not contain asset %s", name)
}

func resolveUpdateURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid asset URL %q: %w", raw, err)
	}
	if u.IsAbs() {
		return u.String(), nil
	}
	base, err := url.Parse(strings.TrimRight(updateGitHubAPIBaseURL, "/") + "/")
	if err != nil {
		return "", err
	}
	return base.ResolveReference(u).String(), nil
}

func parseChecksums(body string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields[0]) != 64 {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		out[name] = strings.ToLower(fields[0])
	}
	return out
}

func extractPXSBinary(archive []byte, archiveName string) ([]byte, error) {
	want := "pxs"
	if updateGOOS == "windows" {
		want = "pxs.exe"
	}
	if strings.HasSuffix(archiveName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, fmt.Errorf("open zip archive: %w", err)
		}
		for _, f := range zr.File {
			if path.Base(strings.ReplaceAll(f.Name, "\\", "/")) != want || !f.FileInfo().Mode().IsRegular() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(io.LimitReader(rc, 256*1024*1024))
			_ = rc.Close()
			if err != nil {
				return nil, err
			}
			return data, nil
		}
		return nil, fmt.Errorf("archive %s did not contain %s", archiveName, want)
	}

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("open gzip archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar archive: %w", err)
		}
		if hdr == nil || hdr.Typeflag != tar.TypeReg || path.Base(hdr.Name) != want {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 256*1024*1024))
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("archive %s contains an empty %s", archiveName, want)
		}
		return data, nil
	}
	return nil, fmt.Errorf("archive %s did not contain %s", archiveName, want)
}

func replaceExecutableAtomically(target string, binary []byte) error {
	target = filepath.Clean(target)
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".pxs-update-*")
	if err != nil {
		return fmt.Errorf("create update temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(binary); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write update binary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync update binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close update binary: %w", err)
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return fmt.Errorf("mark update binary executable: %w", err)
	}

	if updateGOOS != "windows" {
		if err := os.Rename(tmpName, target); err != nil {
			return fmt.Errorf("replace %s: %w", target, err)
		}
		return nil
	}

	// Windows does not permit replacing a running executable in place. Move the
	// current executable aside first, then move the new binary into position.
	oldPath := target + ".old"
	targetExists := false
	if _, err := os.Stat(target); err == nil {
		targetExists = true
		_ = os.Remove(oldPath)
		if err := os.Rename(target, oldPath); err != nil {
			return fmt.Errorf("move current executable aside: %w", err)
		}
	}
	if err := os.Rename(tmpName, target); err != nil {
		if targetExists {
			_ = os.Rename(oldPath, target)
		}
		return fmt.Errorf("install updated executable: %w", err)
	}
	return nil
}

func ensureVersionTag(version string) string {
	version = strings.TrimSpace(version)
	if strings.HasPrefix(version, "v") {
		return version
	}
	return "v" + version
}

func normalizeVersion(version string) string {
	return strings.TrimPrefix(strings.TrimSpace(version), "v")
}

func compareVersions(a, b string) int {
	aMain, aPre := splitVersionPrerelease(a)
	bMain, bPre := splitVersionPrerelease(b)
	aNums := versionNumbers(aMain)
	bNums := versionNumbers(bMain)
	for i := 0; i < 3; i++ {
		if aNums[i] < bNums[i] {
			return -1
		}
		if aNums[i] > bNums[i] {
			return 1
		}
	}
	if aPre == bPre {
		return 0
	}
	if aPre == "" {
		return 1
	}
	if bPre == "" {
		return -1
	}
	return strings.Compare(aPre, bPre)
}

func splitVersionPrerelease(version string) (string, string) {
	parts := strings.SplitN(strings.TrimSpace(version), "-", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return parts[0], ""
}

func versionNumbers(version string) [3]int {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(version), "v"), ".")
	var out [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}
