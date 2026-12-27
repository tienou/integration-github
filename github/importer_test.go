package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PlakarKorp/kloset/connectors"
	"github.com/PlakarKorp/kloset/location"
	"github.com/gofrs/flock"
)

// forge is a minimal GitHub: the listing endpoint, and the repositories
// themselves served by git http-backend.
type forge struct {
	t    *testing.T
	root string
	url  string

	mu     sync.Mutex
	broken map[string]bool
	empty  map[string]bool // git-upload-pack answers nothing
	token  string          // expected by git operations
	appKey *rsa.PublicKey
	hang   chan struct{}  // git operations wait until it's closed
	status map[string]int // forced answers of the API, by path
	users  map[string]bool
}

func newForge(t *testing.T) *forge {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git is needed to serve the test repositories")
	}
	f := &forge{t: t, root: t.TempDir(), token: "t", empty: map[string]bool{}, broken: map[string]bool{}, status: map[string]int{}, users: map[string]bool{}}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(out)), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + f.root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if status := f.status[r.URL.Path]; status != 0 {
			http.Error(w, "forced", status)
			return
		}
		switch {
		case parts[0] == "orgs":
			if f.users[parts[1]] {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(f.list(parts[1], true))
			return
		case r.URL.Path == "/user":
			json.NewEncoder(w).Encode(map[string]any{"login": "Me"})
			return
		case r.URL.Path == "/user/repos":
			json.NewEncoder(w).Encode(f.list("me", true))
			return
		case parts[0] == "users":
			json.NewEncoder(w).Encode(f.list(parts[1], false))
			return
		case parts[0] == "app" && !f.signed(r):
			http.Error(w, "bad JWT", http.StatusUnauthorized)
			return
		case r.URL.Path == "/app/installations":
			json.NewEncoder(w).Encode([]any{map[string]any{"id": 7, "account": map[string]any{"login": "acme"}}})
			return
		case r.URL.Path == "/app/installations/7/access_tokens":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"token": "installation", "expires_at": time.Now().Add(time.Hour)})
			return
		case r.URL.Path == "/installation/repositories":
			if r.Header.Get("Authorization") != "Bearer installation" {
				http.Error(w, "bad credentials", http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"repositories": f.list("acme", true)})
			return
		}
		if f.hang != nil {
			<-f.hang
			return
		}
		f.mu.Lock()
		broken := f.broken[strings.TrimSuffix(parts[1], ".git")]
		f.mu.Unlock()
		if user, password, _ := r.BasicAuth(); user != "x-access-token" || password != f.token {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && f.empty[strings.TrimSuffix(parts[1], ".git")] {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			return
		}
		if broken {
			http.Error(w, "broken", http.StatusInternalServerError)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// signed tells whether r carries a valid JWT of App 1.
func (f *forge) signed(r *http.Request) bool {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 || f.appKey == nil {
		return false
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(f.appKey, crypto.SHA256, digest[:], signature) != nil {
		return false
	}
	var fields struct {
		Iss      string
		Iat, Exp int64
	}
	now := time.Now().Unix()
	return json.Unmarshal(claims, &fields) == nil && fields.Iss == "1" &&
		fields.Iat <= now && fields.Exp > now && fields.Exp-fields.Iat <= 600
}

// list returns the repositories of owner; those named private-* are private.
func (f *forge) list(owner string, private bool) []map[string]any {
	repos := []map[string]any{}
	dirs, _ := filepath.Glob(filepath.Join(f.root, owner, "*.git"))
	for _, dir := range dirs {
		name := strings.TrimSuffix(filepath.Base(dir), ".git")
		if strings.HasPrefix(name, "private-") && !private {
			continue
		}
		repos = append(repos, map[string]any{
			"name":             name,
			"full_name":        owner + "/" + name,
			"clone_url":        f.url + "/" + owner + "/" + name + ".git",
			"temp_clone_token": "SECRET",
			"parent":           map[string]any{"name": "parent", "temp_clone_token": "SECRET"},
			"source":           nil,
			"default_branch":   strings.TrimPrefix(f.git(owner, name, "symbolic-ref", "HEAD"), "refs/heads/"),
		})
	}
	return repos
}

func (f *forge) git(owner, name string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = filepath.Join(f.root, owner, name+".git")
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Errorf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit creates a commit and points ref to it, whatever ref was before.
func (f *forge) commit(owner, name, ref, message string) {
	f.t.Helper()
	tree := f.git(owner, name, "hash-object", "-w", "-t", "tree", os.DevNull)
	f.git(owner, name, "update-ref", ref, f.git(owner, name, "commit-tree", "-m", message, tree))
}

func (f *forge) create(owner, name string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.root, owner, name+".git"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	f.git(owner, name, "init", "-q", "--bare", "-b", "main")
	f.commit(owner, name, "refs/heads/main", owner+"/"+name)
	f.commit(owner, name, "refs/heads/topic", "topic")
	f.git(owner, name, "tag", "v1", "main")
	f.git(owner, name, "tag", "-a", "-m", "v2", "v2", "main")
}

func (f *forge) refs(owner, name string) string {
	return f.git(owner, name, "symbolic-ref", "HEAD") + "\n" + f.git(owner, name, "show-ref")
}

// backup runs the importer, reads every record like plakar would, and
// writes the result to a directory, which it returns.
func (f *forge) backup(owner, cache string, options ...string) (dir string, failures []string, err error) {
	f.t.Helper()
	config := map[string]string{"location": "github://" + owner, "api_url": f.url, "cache_dir": cache, "token": "t"}
	for _, option := range options {
		key, value, _ := strings.Cut(option, "=")
		config[key] = value
	}
	imp, err := NewGithubImporter(context.Background(), &connectors.Options{MaxConcurrency: 2}, "github", config)
	if err != nil {
		return "", nil, err
	}
	defer imp.Close(context.Background())

	records := make(chan *connectors.Record)
	done := make(chan error, 1)
	go func() { done <- imp.Import(context.Background(), records, nil) }()

	dir = f.t.TempDir()
	for record := range records {
		dest := filepath.Join(dir, filepath.FromSlash(record.Pathname))
		switch {
		case record.Err != nil:
			failures = append(failures, record.Pathname)
		case record.FileInfo.IsDir():
			os.MkdirAll(dest, 0o755)
		default:
			content, err := io.ReadAll(record.Reader)
			if err != nil {
				failures = append(failures, record.Pathname)
				continue
			}
			os.MkdirAll(filepath.Dir(dest), 0o755)
			if err := os.WriteFile(dest, content, 0o644); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	return dir, failures, <-done
}

// check backs owner up and compares the copy of name with the original.
func (f *forge) check(owner, name, cache string) {
	f.t.Helper()
	dir, failures, err := f.backup(owner, cache)
	if err != nil || len(failures) > 0 {
		f.t.Fatalf("backup: %v, failures: %v", err, failures)
	}
	restored := &forge{t: f.t, root: f.t.TempDir()}
	if err := os.Rename(dir, filepath.Join(restored.root, owner)); err != nil {
		f.t.Fatal(err)
	}
	if got, want := restored.refs(owner, name), f.refs(owner, name); got != want {
		f.t.Fatalf("restored refs differ, got:\n%s\nwant:\n%s", got, want)
	}
	restored.git(owner, name, "fsck", "--full", "--strict")
}

func TestMirrorFollowsOrigin(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.check("acme", "one", cache)

	f.commit("acme", "one", "refs/heads/main", "rewritten")
	f.git("acme", "one", "update-ref", "-d", "refs/heads/topic")
	f.git("acme", "one", "tag", "-f", "v1", "main")
	f.git("acme", "one", "tag", "-d", "v2")
	f.check("acme", "one", cache)

	f.git("acme", "one", "branch", "-m", "main", "trunk")
	f.git("acme", "one", "symbolic-ref", "HEAD", "refs/heads/trunk")
	f.check("acme", "one", cache)
}

// An update must not touch the refs that didn't change: removing them, even
// for an instant, is enough for a concurrent reader to miss them.
func TestUpdateKeepsUnchangedRefs(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.check("acme", "one", cache)

	paths := []string{"refs/heads/topic", "refs/tags/v1", "refs/tags/v2"}
	before := map[string]os.FileInfo{}
	for _, path := range paths {
		info, err := os.Stat(filepath.Join(cache, "one.git", path))
		if err != nil {
			t.Fatal(err)
		}
		before[path] = info
	}
	f.commit("acme", "one", "refs/heads/main", "more")
	f.check("acme", "one", cache)
	for _, path := range paths {
		info, err := os.Stat(filepath.Join(cache, "one.git", path))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(before[path].ModTime()) || !os.SameFile(info, before[path]) {
			t.Errorf("%s was rewritten", path)
		}
	}
}

func TestSameNameInTwoOrganizations(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.create("beta", "one")
	f.check("acme", "one", cache)
	f.check("beta", "one", cache)
	f.check("acme", "one", cache)
}

func TestFailures(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.create("acme", "two")
	f.check("acme", "two", cache)

	f.broken["two"] = true
	dir, failures, err := f.backup("acme", cache)
	if err != nil {
		t.Fatalf("one failure must not lose the other repositories: %v", err)
	}
	if len(failures) != 1 || failures[0] != "/two.git" {
		t.Errorf("failures: %v", failures)
	}
	for _, name := range []string{"one", "two"} { // two from its previous state
		restored := &forge{t: t, root: filepath.Dir(dir)}
		if got, want := restored.refs(filepath.Base(dir), name), f.refs("acme", name); got != want {
			t.Errorf("%s differs, got:\n%s\nwant:\n%s", name, got, want)
		}
	}

	// a damaged mirror is not worth keeping
	damage(t, cache, "two", ".pack")
	dir, _, err = f.backup("acme", cache)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "two.git")); err == nil {
		t.Error("a damaged mirror was backed up")
	}

	f.broken["one"] = true
	if _, _, err := f.backup("acme", cache); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("a backup without any repository succeeded, or gave no reason: %v", err)
	}
}

func TestNoRepository(t *testing.T) {
	f := newForge(t)
	if _, _, err := f.backup("nobody", t.TempDir()); err == nil {
		t.Error("an empty backup succeeded")
	}
}

func TestSinglePass(t *testing.T) {
	if (&GithubImporter{}).Flags()&location.FLAG_STREAM == 0 {
		t.Error("plakar would run two importers on the same mirrors")
	}
}

// damage alters the files of the mirror of name that end in ext.
func damage(t *testing.T, cache, name, ext string) {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(cache, name+".git", "objects", "pack", "*"+ext))
	if len(paths) == 0 {
		t.Fatalf("no %s to damage", ext)
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if ext == ".idx" {
			// the location of an object: the index still loads
			copy(content[len(content)-44:], "\x7f\xff\xff\xff")
		} else {
			clear(content)
		}
		os.Chmod(path, 0o644)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDamagedMirrorIsReplaced(t *testing.T) {
	for _, ext := range []string{".pack", ".idx"} {
		for _, push := range []bool{false, true} {
			f, cache := newForge(t), t.TempDir()
			f.create("acme", "one")
			f.check("acme", "one", cache)
			damage(t, cache, "one", ext)
			if push {
				f.commit("acme", "one", "refs/heads/main", "more")
			}
			f.check("acme", "one", cache)
		}
	}
}

func TestTimeout(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.hang = make(chan struct{})
	defer close(f.hang)

	done := make(chan error, 1)
	go func() {
		_, _, err := f.backup("acme", cache, "timeout=1s")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the backup succeeded")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still waiting for the server")
	}
}

func TestLockedMirror(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	lock := flock.New(filepath.Join(cache, ".one.flock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	// don't leave a waiting importer behind if it ignores the timeout
	timer := time.AfterFunc(10*time.Second, func() { lock.Unlock() })
	defer func() {
		timer.Stop()
		lock.Unlock()
	}()
	start := time.Now()
	_, _, err := f.backup("acme", cache, "timeout=1s")
	if err == nil || time.Since(start) > 8*time.Second {
		t.Errorf("the backup didn't give up: %v after %v", err, time.Since(start))
	}
}

func TestMissingPack(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.check("acme", "one", cache)
	packdir := filepath.Join(cache, "one.git", "objects", "pack")
	if err := os.RemoveAll(packdir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(packdir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.broken["one"] = true
	f.create("acme", "two")
	dir, _, err := f.backup("acme", cache)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "one.git")); err == nil {
		t.Error("a mirror without its objects was backed up")
	}
}

func TestPersonalAccount(t *testing.T) {
	f := newForge(t)
	f.users["me"] = true
	f.create("me", "public")
	f.create("me", "private-one")
	f.check("me", "private-one", t.TempDir())
}

func TestListingErrors(t *testing.T) {
	f := newForge(t)
	f.create("acme", "public")
	f.create("acme", "private-one")
	f.status["/orgs/acme/repos"] = http.StatusBadGateway
	t.Setenv("TMPDIR", t.TempDir())
	if _, err := NewGithubImporter(context.Background(), &connectors.Options{}, "github",
		map[string]string{"location": "github://acme", "api_url": f.url}); err == nil {
		t.Error("the listing error was ignored")
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestReadErrorsAreCounted(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.check("acme", "one", cache)
	unreadable := filepath.Join(cache, "one.git", "logs")
	if err := os.Mkdir(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	_, failures, err := f.backup("acme", cache)
	if err != nil {
		t.Fatal(err)
	}
	// plakar only counts the errors located inside the snapshot
	if len(failures) != 1 || failures[0] != "/one.git/logs" {
		t.Errorf("failures: %v", failures)
	}
}

func TestMetadataHoldsNoCredential(t *testing.T) {
	f := newForge(t)
	f.create("acme", "one")
	dir, _, err := f.backup("acme", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "_metadata", "one.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "acme/one") || strings.Contains(string(content), "SECRET") {
		t.Errorf("metadata: %s", content)
	}
}

func TestAppWithInlineKey(t *testing.T) {
	f := newForge(t)
	f.create("acme", "private-one")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.appKey, f.token = &key.PublicKey, "installation"
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	dir, failures, err := f.backup("acme", t.TempDir(), "app_id=1", "private_key=\n  "+string(encoded))
	if err != nil || len(failures) > 0 {
		t.Fatalf("backup: %v, failures: %v", err, failures)
	}
	if _, err := os.Stat(filepath.Join(dir, "private-one.git", "HEAD")); err != nil {
		t.Error(err)
	}
}

func TestAppTokenIsRenewed(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issued, life := 0, time.Minute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issued++
		json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprint(issued), "expires_at": time.Now().Add(life)})
	}))
	defer srv.Close()
	app := &appAuth{appID: "1", installationID: "7", key: key, apiURL: srv.URL, client: srv.Client()}

	for _, want := range []string{"1", "2", "2"} { // the first is about to expire
		if got, err := app.currentToken(context.Background()); err != nil || got != want {
			t.Fatalf("got token %s, want %s: %v", got, want, err)
		}
		life = time.Hour
	}
}

func TestMangledKeyIsNotDisplayed(t *testing.T) {
	_, err := NewGithubImporter(context.Background(), &connectors.Options{}, "github",
		map[string]string{"location": "github://acme", "app_id": "1", "private_key": "MIISECRET\nMORE"})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("got %v", err)
	}
}

// An empty answer to a fetch or a clone must neither pass for a success nor
// cost the mirror.
func TestEmptyAnswer(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.create("acme", "two")
	previous := f.refs("acme", "one")
	f.check("acme", "one", cache)

	f.commit("acme", "one", "refs/heads/main", "more")
	f.commit("acme", "one", "refs/heads/new", "more")
	f.git("acme", "one", "update-ref", "-d", "refs/heads/topic")
	f.empty["one"] = true
	for range 2 {
		dir, failures, err := f.backup("acme", cache)
		if err != nil || len(failures) != 1 || failures[0] != "/one.git" {
			t.Fatalf("backup: %v, failures: %v", err, failures)
		}
		restored := &forge{t: t, root: filepath.Dir(dir)}
		if got := restored.refs(filepath.Base(dir), "one"); got != previous {
			t.Fatalf("got:\n%s\nwant the previous state:\n%s", got, previous)
		}
		restored.git(filepath.Base(dir), "one", "fsck", "--full", "--strict")
	}

	dir, failures, err := f.backup("acme", t.TempDir())
	if err != nil || len(failures) != 1 {
		t.Fatalf("backup: %v, failures: %v", err, failures)
	}
	if _, err := os.Stat(filepath.Join(dir, "one.git")); err == nil {
		t.Error("an empty clone was backed up")
	}

	f.empty["one"] = false
	f.check("acme", "one", cache)
}

// Plakar may read the content long after it got the records.
func TestRefsAreReadWithTheirObjects(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	imp, err := NewGithubImporter(context.Background(), &connectors.Options{}, "github",
		map[string]string{"location": "github://acme", "api_url": f.url, "cache_dir": cache, "token": "t"})
	if err != nil {
		t.Fatal(err)
	}
	records := make(chan *connectors.Record, 1000)
	if err := imp.Import(context.Background(), records, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(cache, "one.git", "refs")); err != nil {
		t.Fatal(err)
	}
	seen := false
	for record := range records {
		if record.Pathname == "/one.git/refs/heads/main" {
			content, err := io.ReadAll(record.Reader)
			seen = err == nil && strings.TrimSpace(string(content)) == f.git("acme", "one", "rev-parse", "main")
		}
	}
	if !seen {
		t.Error("the ref of the time of the walk is gone")
	}
}

func TestTemporaryFiles(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.commit("acme", "one", "refs/heads/tmp_pack_1", "a branch, not a leftover")
	f.check("acme", "one", cache)
	leftover := filepath.Join(cache, "one.git", "objects", "pack", "tmp_pack_2")
	if err := os.WriteFile(leftover, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.check("acme", "one", cache)
	if _, err := os.Stat(leftover); err == nil {
		t.Error("the leftover is still there")
	}
}

func TestTokenWithoutUser(t *testing.T) {
	f := newForge(t)
	f.users["me"] = true
	f.status["/user"] = http.StatusForbidden
	f.create("me", "public")
	f.check("me", "public", t.TempDir())
}

func TestMissingDefaultBranch(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.git("acme", "one", "symbolic-ref", "HEAD", "refs/heads/gone")
	f.check("acme", "one", cache)
	f.check("acme", "one", cache)
}

func TestEmptyRepository(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	if err := os.MkdirAll(filepath.Join(f.root, "acme", "one.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.git("acme", "one", "init", "-q", "--bare", "-b", "main")
	for range 2 {
		dir, failures, err := f.backup("acme", cache)
		if err != nil || len(failures) > 0 {
			t.Fatalf("backup: %v, failures: %v", err, failures)
		}
		restored := &forge{t: t, root: filepath.Dir(dir)}
		restored.git(filepath.Base(dir), "one", "rev-parse", "--is-bare-repository")
	}
	f.commit("acme", "one", "refs/heads/main", "first")
	f.check("acme", "one", cache)
}

// Rewriting a ref can fail, for want of space: leave alone those that a failed
// update didn't move.
func TestFailedUpdateKeepsUnchangedRefs(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.create("acme", "two")
	f.check("acme", "one", cache)
	path := filepath.Join(cache, "one.git", "refs", "tags", "v1")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	f.commit("acme", "one", "refs/heads/main", "more")
	f.empty["one"] = true
	if _, failures, err := f.backup("acme", cache); err != nil || len(failures) != 1 {
		t.Fatalf("backup: %v, failures: %v", err, failures)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || !os.SameFile(before, after) {
		t.Error("an unchanged ref was rewritten")
	}
}

func TestFailedUpdateRestoresReplacedBranch(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.create("acme", "two")
	previous := f.refs("acme", "one")
	f.check("acme", "one", cache)

	f.git("acme", "one", "update-ref", "-d", "refs/heads/topic")
	f.commit("acme", "one", "refs/heads/topic/a/b", "more")
	f.empty["one"] = true
	dir, failures, err := f.backup("acme", cache)
	if err != nil || len(failures) != 1 {
		t.Fatalf("backup: %v, failures: %v", err, failures)
	}
	restored := &forge{t: t, root: filepath.Dir(dir)}
	if got := restored.refs(filepath.Base(dir), "one"); got != previous {
		t.Errorf("got:\n%s\nwant the previous state:\n%s", got, previous)
	}
}

func TestMirrorConfiguration(t *testing.T) {
	f, cache := newForge(t), t.TempDir()
	f.create("acme", "one")
	f.check("acme", "one", cache)
	mirror := &forge{t: t, root: filepath.Dir(cache)}
	if got := mirror.git(filepath.Base(cache), "one", "config", "remote.origin.fetch"); got != "+refs/*:refs/*" {
		t.Errorf("remote.origin.fetch is %s", got)
	}
}
