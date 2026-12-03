// Package update keeps the installed binary current with this repo's releases.
//
// Flow: find the newest release on the configured channel, download the binary for this arch plus
// SHA256SUMS and its signature (ed25519, or RSA as signed with the Android app's key), verify both against the public key compiled into the running
// binary, swap the binary atomically (keeping the old one as .prev), and restart. A verifier started
// from the old binary checks that the new one reported healthy in time and rolls back if not.
package update

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	SumsAsset = "SHA256SUMS"
	SigAsset  = "SHA256SUMS.sig"
	// HealthTimeout is how long a freshly installed binary has to confirm it is healthy.
	HealthTimeout = 90 * time.Second
)

func BinaryAsset(goarch string) string { return "pve-runners-linux-" + goarch }

type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type Release struct {
	Tag        string    `json:"tag_name"`
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Published  time.Time `json:"published_at"`
	Assets     []Asset   `json:"assets"`
}

func (r Release) Asset(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return Asset{}, false
}

// Release tags of this tool. The repository is a monorepo (ServerTooling/DellServerTools) whose other
// components publish their own releases, including plain build-N and vX.Y.Z tags for the Android app,
// so only tags with these prefixes are ever tool updates.
const (
	BuildTagPrefix  = "pve-runners-build-" // every push to main: the edge channel
	StableTagPrefix = "pve-runners-v"      // tagged versions: the stable channel (and edge)
)

// OnChannel reports whether a release tag belongs to a channel. Edge takes every tool build
// (pve-runners-build-N and pve-runners-vX.Y.Z); stable only tagged versions. Template image releases
// and other components' releases are never tool updates.
func OnChannel(tag, channel string) bool {
	isBuild, isStable := buildNumber(tag) >= 0, stableVersion(tag) != nil
	if channel == "stable" {
		return isStable
	}
	return isBuild || isStable
}

// Exec runs a host command (systemctl, systemd-run); swapped out in tests.
type Exec func(ctx context.Context, name string, args ...string) error

type Updater struct {
	Repo      string // owner/name
	APIBase   string
	WebBase   string // https://github.com when empty; used when the API is rate limited
	HTTP      *http.Client
	Channel   string
	Version   string
	GOARCH    string
	PublicKey string // base64 DER SPKI
	BinPath   string
	StateDir  string
	Exec      Exec
	Now       func() time.Time
}

// MinRSABits is the smallest RSA update key accepted; shorter keys are forgeable in practice.
const MinRSABits = 2048

// ParsePublicKey decodes a base64 DER (SPKI) key as `openssl pkey -pubout -outform DER` writes it:
// ed25519, or RSA of at least MinRSABits (the Android app's release key, which signs releases now).
func ParsePublicKey(b64 string) (crypto.PublicKey, error) {
	if b64 == "" {
		return nil, errors.New("this build has no update signing key; self-update is disabled")
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("update key: %w", err)
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("update key: %w", err)
	}
	switch k := k.(type) {
	case ed25519.PublicKey:
		return k, nil
	case *rsa.PublicKey:
		if k.N.BitLen() < MinRSABits {
			return nil, fmt.Errorf("update key: RSA key of %d bits is shorter than %d", k.N.BitLen(), MinRSABits)
		}
		return k, nil
	}
	return nil, errors.New("update key is neither ed25519 nor RSA")
}

func (u *Updater) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "pve-runners")
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{URL: url, Status: resp.StatusCode}
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// HTTPError is a non-200 answer.
type HTTPError struct {
	URL    string
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Status) }

// RateLimited reports GitHub's API refusing for rate limits. Anonymous calls get 60 an hour, shared
// with every other device behind the host's public IP, so frequent checks run out.
func RateLimited(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusForbidden || he.Status == http.StatusTooManyRequests)
}

// buildNumber is N for pve-runners-build-N, else -1.
func buildNumber(tag string) int {
	rest, ok := strings.CutPrefix(tag, BuildTagPrefix)
	if !ok || rest == "" || len(rest) > 9 || strings.Trim(rest, "0123456789") != "" {
		return -1
	}
	n := 0
	for _, c := range rest {
		n = n*10 + int(c-'0')
	}
	return n
}

// stableVersion is [major minor patch] for pve-runners-vX.Y.Z, else nil.
func stableVersion(tag string) []int {
	rest, ok := strings.CutPrefix(tag, StableTagPrefix)
	if !ok {
		return nil
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return nil
	}
	v := make([]int, 3)
	for i, p := range parts {
		if n := buildNumber(BuildTagPrefix + p); n >= 0 {
			v[i] = n
		} else {
			return nil
		}
	}
	return v
}

// newestTag picks from tag names (no publish dates): the highest build number on edge, the highest
// version on stable.
func newestTag(tags []string, channel string, skip []string) string {
	best := ""
	for _, t := range tags {
		if !OnChannel(t, channel) || slices.Contains(skip, t) {
			continue
		}
		switch {
		case best == "":
			best = t
		case channel == "stable":
			if slices.Compare(stableVersion(t), stableVersion(best)) > 0 {
				best = t
			}
		case buildNumber(t) > buildNumber(best) || (buildNumber(best) < 0 && buildNumber(t) >= 0):
			best = t
		}
	}
	return best
}

// tagsFromGit lists the repository's tags through git's smart-HTTP ref advertisement on github.com,
// which isn't counted against the API limit (and, unlike /releases/latest, works in a monorepo whose
// "latest" release belongs to another component). Lines look like "<4 hex len><sha> refs/tags/<tag>".
func tagsFromGit(body []byte) []string {
	var tags []string
	for _, line := range strings.Split(string(body), "\n") {
		_, ref, ok := strings.Cut(line, " refs/tags/")
		if !ok {
			continue
		}
		ref, _, _ = strings.Cut(ref, "\x00") // capabilities follow the first ref
		if strings.HasSuffix(ref, "^{}") || strings.ContainsAny(ref, "/ ") {
			continue
		}
		tags = append(tags, ref)
	}
	return tags
}

// latestFromWeb finds the newest tool release on the channel through github.com when the API is rate
// limited: tags from git's ref advertisement, assets at their fixed download URLs. A tag pushed a
// moment before its assets just fails to download until the next check. The download is still
// verified against the signed SHA256SUMS, so these URLs need no trust of their own.
func (u *Updater) latestFromWeb(ctx context.Context) (*Release, error) {
	web := strings.TrimRight(u.WebBase, "/")
	if web == "" {
		web = "https://github.com"
	}
	body, err := u.get(ctx, web+"/"+u.Repo+".git/info/refs?service=git-upload-pack", 8<<20)
	if err != nil {
		return nil, err
	}
	tag := newestTag(tagsFromGit(body), u.Channel, u.skipped())
	if tag == "" {
		return nil, fmt.Errorf("no %s release tag found at %s", u.Channel, web+"/"+u.Repo)
	}
	r := &Release{Tag: tag}
	for _, n := range []string{BinaryAsset(u.GOARCH), SumsAsset, SigAsset} {
		r.Assets = append(r.Assets, Asset{Name: n, URL: web + "/" + u.Repo + "/releases/download/" + tag + "/" + n})
	}
	return r, nil
}

func (u *Updater) skipFile() string    { return filepath.Join(u.StateDir, "update-skip") }
func (u *Updater) pendingFile() string { return filepath.Join(u.StateDir, "update-pending.json") }

func (u *Updater) skipped() []string {
	b, _ := os.ReadFile(u.skipFile())
	return strings.Fields(string(b))
}

// Latest returns the newest release on the channel that this host should move to, or nil if the
// running build is current. Dev builds never update.
func (u *Updater) Latest(ctx context.Context) (*Release, error) {
	if u.Version == "dev" || u.Version == "" {
		return nil, nil
	}
	body, err := u.get(ctx, strings.TrimRight(u.APIBase, "/")+"/repos/"+u.Repo+"/releases?per_page=100", 8<<20)
	if RateLimited(err) {
		r, werr := u.latestFromWeb(ctx)
		if werr != nil {
			return nil, fmt.Errorf("%w; fallback: %v", err, werr)
		}
		if r.Tag == u.Version {
			return nil, nil
		}
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var rels []Release
	if err := json.Unmarshal(body, &rels); err != nil {
		return nil, fmt.Errorf("parse releases: %w", err)
	}
	skip := u.skipped()
	var best *Release
	for i := range rels {
		r := &rels[i]
		if r.Draft || r.Prerelease || !OnChannel(r.Tag, u.Channel) || slices.Contains(skip, r.Tag) {
			continue
		}
		if _, ok := r.Asset(BinaryAsset(u.GOARCH)); !ok {
			continue
		}
		if best == nil || r.Published.After(best.Published) {
			best = r
		}
	}
	if best == nil || best.Tag == u.Version {
		return nil, nil
	}
	return best, nil
}

// Download fetches and verifies the release binary, returning its bytes.
func (u *Updater) Download(ctx context.Context, r *Release) ([]byte, error) {
	key, err := ParsePublicKey(u.PublicKey)
	if err != nil {
		return nil, err
	}
	name := BinaryAsset(u.GOARCH)
	assets := map[string]Asset{}
	for _, n := range []string{name, SumsAsset, SigAsset} {
		a, ok := r.Asset(n)
		if !ok {
			return nil, fmt.Errorf("release %s has no %s", r.Tag, n)
		}
		assets[n] = a
	}
	sums, err := u.get(ctx, assets[SumsAsset].URL, 1<<20)
	if err != nil {
		return nil, err
	}
	sig, err := u.get(ctx, assets[SigAsset].URL, 4<<10)
	if err != nil {
		return nil, err
	}
	if err := VerifySums(key, sums, sig); err != nil {
		return nil, fmt.Errorf("release %s: %w; refusing to install", r.Tag, err)
	}
	want := SumFor(sums, name)
	if want == "" {
		return nil, fmt.Errorf("release %s: %s not listed in SHA256SUMS", r.Tag, name)
	}
	bin, err := u.get(ctx, assets[name].URL, 200<<20)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(bin)
	if hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("release %s: %s checksum mismatch", r.Tag, name)
	}
	return bin, nil
}

// VerifySums checks the base64 signature over a SHA256SUMS file: ed25519, or RSA PKCS#1 v1.5 over
// SHA-256 (what `openssl dgst -sha256 -sign` writes). Tool updates and template images share the key,
// so a host trusts exactly what this repo's CI signed.
func VerifySums(key crypto.PublicKey, sums, sig []byte) error {
	bad := errors.New("SHA256SUMS signature does not verify")
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil {
		return bad
	}
	switch k := key.(type) {
	case ed25519.PublicKey:
		if ed25519.Verify(k, sums, b) {
			return nil
		}
	case *rsa.PublicKey:
		h := sha256.Sum256(sums)
		if rsa.VerifyPKCS1v15(k, crypto.SHA256, h[:], b) == nil {
			return nil
		}
	}
	return bad
}

// SumFor returns the hex SHA-256 listed for name in a SHA256SUMS file, or "".
func SumFor(sums []byte, name string) string {
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return f[0]
		}
	}
	return ""
}

type pending struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	Deadline time.Time `json:"deadline"`
}

// Install swaps in a verified binary, keeps the current one as .prev, records the pending update,
// schedules the verifier (run from the old, known-good binary) and restarts the service.
func (u *Updater) Install(ctx context.Context, tag string, bin []byte) error {
	if err := os.MkdirAll(u.StateDir, 0o700); err != nil {
		return err
	}
	cur, err := os.ReadFile(u.BinPath)
	if err != nil {
		return err
	}
	prev := u.BinPath + ".prev"
	if err := writeAtomic(prev, cur, 0o755); err != nil {
		return err
	}
	p, _ := json.Marshal(pending{From: u.Version, To: tag, Deadline: u.Now().Add(HealthTimeout)})
	if err := writeAtomic(u.pendingFile(), p, 0o600); err != nil {
		return err
	}
	if err := writeAtomic(u.BinPath, bin, 0o755); err != nil {
		return err
	}
	if err := u.Exec(ctx, "systemd-run", "--unit=pve-runners-update-verify", "--collect",
		fmt.Sprintf("--on-active=%d", int(HealthTimeout.Seconds())), prev, "update", "verify"); err != nil {
		return fmt.Errorf("schedule update verifier: %w", err)
	}
	return u.Exec(ctx, "systemctl", "--no-block", "restart", "pve-runners.service")
}

// Pending reports whether an installed update is still waiting for its health confirmation; no new
// update starts until it is resolved.
func (u *Updater) Pending() bool {
	_, err := os.Stat(u.pendingFile())
	return err == nil
}

// Confirm is called by a freshly started binary once its self-check passes.
func (u *Updater) Confirm(version string) error {
	b, err := os.ReadFile(u.pendingFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p pending
	if json.Unmarshal(b, &p) == nil && p.To != version {
		return nil // a different update is pending; leave it to the verifier
	}
	return os.Remove(u.pendingFile())
}

// Verify runs from the previous binary after the health window. If the new binary never confirmed,
// it is replaced by .prev, its tag is skipped from now on, and the service restarts on the old build.
func (u *Updater) Verify(ctx context.Context) (rolledBack string, err error) {
	b, err := os.ReadFile(u.pendingFile())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var p pending
	if err := json.Unmarshal(b, &p); err != nil {
		return "", err
	}
	prev, err := os.ReadFile(u.BinPath + ".prev")
	if err != nil {
		return "", fmt.Errorf("cannot roll back, no previous binary: %w", err)
	}
	if err := writeAtomic(u.BinPath, prev, 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(u.skipFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintln(f, p.To)
	f.Close()
	_ = os.Remove(u.pendingFile())
	return p.To, u.Exec(ctx, "systemctl", "--no-block", "restart", "pve-runners.service")
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
