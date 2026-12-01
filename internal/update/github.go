package update

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	maxBinary = 64 << 20
	maxSums   = 64 << 10
	maxAPI    = 1 << 20
	// SumsAsset lists "<sha256>  <asset>" for every binary of a release.
	SumsAsset = "SHA256SUMS"
)

// AssetName is the release file for this platform, as the release workflow
// names it.
func AssetName() string { return "nanoagent-" + runtime.GOOS + "-" + runtime.GOARCH }

var (
	repoRe  = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)
	tokenRe = regexp.MustCompile(`^(github_pat_|ghp_)[A-Za-z0-9_]{20,255}$`)
)

// ValidRepo checks "owner/name".
func ValidRepo(s string) error {
	if !repoRe.MatchString(s) {
		return errors.New("use owner/name")
	}
	return nil
}

// ValidToken checks the shape of a GitHub token.
func ValidToken(s string) error {
	if !tokenRe.MatchString(s) {
		return errors.New("expected a github_pat_… or ghp_… token")
	}
	return nil
}

// GitHub reads releases of one repository. Token may be empty for a public
// repository.
type GitHub struct {
	API   string // empty for https://api.github.com
	Repo  func() (repo, token string)
	HTTP  *http.Client
	Asset string // empty for AssetName()
}

type ghAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"` // API URL; downloads with Accept: octet-stream
	Size int64  `json:"size"`
}

type ghRelease struct {
	Tag       string    `json:"tag_name"`
	Name      string    `json:"name"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	Draft     bool      `json:"draft"`
	Published time.Time `json:"published_at"`
	Assets    []ghAsset `json:"assets"`
}

func (g *GitHub) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{
		Timeout: 2 * time.Minute,
		// Assets redirect to a signed download URL. Go drops the token when the
		// host changes; only GitHub's hosts are followed.
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			h := r.URL.Hostname()
			if len(via) > 3 || r.URL.Scheme != "https" ||
				!(h == "github.com" || strings.HasSuffix(h, ".github.com") || strings.HasSuffix(h, ".githubusercontent.com")) {
				return errors.New("unexpected redirect")
			}
			return nil
		},
	}
}

func (g *GitHub) get(ctx context.Context, u, accept string, limit int64) ([]byte, error) {
	repo, token := g.Repo()
	if repo == "" {
		return nil, errors.New("github.repo is not set: /set github.repo owner/name")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "nanoagent-updater")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("GitHub is unreachable")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errors.New("not found on GitHub: check github.repo, and github.token for a private repository")
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("GitHub rejected github.token")
	case resp.StatusCode == http.StatusForbidden:
		return nil, errors.New("GitHub refused the request (token permissions or rate limit)")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errors.New("download interrupted")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("download larger than expected")
	}
	return b, nil
}

func (g *GitHub) base() string {
	if g.API != "" {
		return strings.TrimRight(g.API, "/")
	}
	return "https://api.github.com"
}

// release fetches tag, or the latest release when tag is empty.
func (g *GitHub) release(ctx context.Context, tag string) (ghRelease, error) {
	repo, _ := g.Repo()
	if err := ValidRepo(repo); err != nil {
		return ghRelease{}, errors.New("github.repo is not set: /set github.repo owner/name")
	}
	u := g.base() + "/repos/" + repo + "/releases/latest"
	if tag != "" {
		if !versionRe.MatchString(tag) {
			return ghRelease{}, errors.New("invalid version")
		}
		u = g.base() + "/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	}
	b, err := g.get(ctx, u, "application/vnd.github+json", maxAPI)
	if err != nil {
		return ghRelease{}, err
	}
	var r ghRelease
	if err := json.Unmarshal(b, &r); err != nil || r.Tag == "" {
		return ghRelease{}, errors.New("unexpected answer from GitHub")
	}
	if r.Draft {
		return ghRelease{}, errors.New("that release is a draft")
	}
	return r, nil
}

func (r ghRelease) asset(name string) (ghAsset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return ghAsset{}, false
}

// download fetches this platform's binary and checks it against SHA256SUMS.
func (g *GitHub) download(ctx context.Context, r ghRelease) ([]byte, error) {
	name := g.Asset
	if name == "" {
		name = AssetName()
	}
	bin, ok := r.asset(name)
	if !ok {
		return nil, fmt.Errorf("release %s has no %s", r.Tag, name)
	}
	sums, ok := r.asset(SumsAsset)
	if !ok {
		return nil, fmt.Errorf("release %s has no %s", r.Tag, SumsAsset)
	}
	if bin.Size > maxBinary {
		return nil, errors.New("the binary is larger than expected")
	}
	list, err := g.get(ctx, sums.URL, "application/octet-stream", maxSums)
	if err != nil {
		return nil, err
	}
	want, ok := sumFor(list, name)
	if !ok {
		return nil, fmt.Errorf("%s does not list %s", SumsAsset, name)
	}
	b, err := g.get(ctx, bin.URL, "application/octet-stream", maxBinary)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(b)
	if hex.EncodeToString(got[:]) != want {
		return nil, errors.New("checksum mismatch: the download was discarded")
	}
	return b, nil
}

// sumFor reads sha256sum output: "<hex>  <name>" or "<hex> *<name>".
func sumFor(list []byte, name string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(list))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			if _, err := hex.DecodeString(f[0]); err == nil {
				return strings.ToLower(f[0]), true
			}
		}
	}
	return "", false
}
