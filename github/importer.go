package github

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PlakarKorp/kloset/connectors"
	"github.com/PlakarKorp/kloset/connectors/importer"
	"github.com/PlakarKorp/kloset/location"
	"github.com/PlakarKorp/kloset/objects"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/gofrs/flock"
)

// GithubImporter backs up all the repositories of a GitHub organization
// (or user, or a single repository) as bare git mirrors, plus a JSON
// dump of each repository's API metadata.
//
// Locations:
//
//	github://<org>            all repositories of an org or user
//	github://<org>/<repo>     a single repository
//
// Configuration:
//
//	token            GitHub token (falls back to $GITHUB_TOKEN)
//	api_url          API base URL, for GitHub Enterprise Server
//	                 (default https://api.github.com)
//	cache_dir        persistent directory for the git mirrors; reused
//	                 across runs so only new objects are fetched
//	                 (default: a throwaway temp dir)
//	include_forks    back up forked repositories (default true)
//	include_archived back up archived repositories (default true)
//	metadata         dump per-repo API metadata JSON (default true)
//	timeout          longest time to spend updating a repository, four
//	                 times as much to clone it (default 1h)
type GithubImporter struct {
	opts  *connectors.Options
	owner string
	repo  string

	token  string
	app    *appAuth
	apiURL string
	origin string

	cacheDir  string
	keepCache bool

	includeForks    bool
	includeArchived bool
	withMetadata    bool
	timeout         time.Duration

	client *http.Client
	repos  []*Repository
}

func init() {
	importer.Register("github", location.FLAG_STREAM, NewGithubImporter)
}

func configBool(config map[string]string, key string, def bool) (bool, error) {
	value, ok := config[key]
	if !ok || value == "" {
		return def, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return def, fmt.Errorf("invalid value for %s: %q", key, value)
	}
	return parsed, nil
}

func NewGithubImporter(ctx context.Context, opts *connectors.Options, name string, config map[string]string) (importer.Importer, error) {
	target := strings.TrimPrefix(config["location"], "github://")
	target = strings.Trim(target, "/")
	if target == "" {
		return nil, fmt.Errorf("missing organization in location, expected github://<org>[/<repo>]")
	}

	parts := strings.SplitN(target, "/", 2)
	owner := parts[0]
	repo := ""
	if len(parts) == 2 {
		repo = parts[1]
	}

	token := config["token"]
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}

	apiURL := strings.TrimSuffix(config["api_url"], "/")
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	parsed, err := url.Parse(apiURL)
	if err != nil {
		return nil, fmt.Errorf("invalid api_url: %w", err)
	}
	origin := strings.TrimPrefix(parsed.Host, "api.")

	includeForks, err := configBool(config, "include_forks", true)
	if err != nil {
		return nil, err
	}
	includeArchived, err := configBool(config, "include_archived", true)
	if err != nil {
		return nil, err
	}
	withMetadata, err := configBool(config, "metadata", true)
	if err != nil {
		return nil, err
	}

	timeout := time.Hour
	if value := config["timeout"]; value != "" {
		if timeout, err = time.ParseDuration(value); err != nil || timeout <= 0 {
			return nil, fmt.Errorf("invalid value for timeout: %q", value)
		}
	}

	client := &http.Client{Timeout: 5 * time.Minute}

	var app *appAuth
	if appID := config["app_id"]; appID != "" {
		// `plakar source show` hides private_key but not private_key_pem,
		// so let the former hold the key itself too
		pemData := strings.TrimSpace(config["private_key_pem"])
		path := strings.TrimSpace(config["private_key"])
		if strings.Contains(path, "-----BEGIN") {
			pemData = path
		}
		if pemData == "" {
			if path == "" {
				return nil, fmt.Errorf("app_id given but no private_key")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				// leave the value out, in case it's a mangled key
				var pathErr *fs.PathError
				if errors.As(err, &pathErr) {
					err = pathErr.Err
				}
				return nil, fmt.Errorf("reading the file named by private_key: %w", err)
			}
			pemData = string(raw)
		}
		app, err = newAppAuth(appID, config["installation_id"], pemData, apiURL, owner, client)
		if err != nil {
			return nil, err
		}
	}

	g := &GithubImporter{
		opts:            opts,
		owner:           owner,
		repo:            repo,
		token:           token,
		app:             app,
		apiURL:          apiURL,
		origin:          origin,
		includeForks:    includeForks,
		includeArchived: includeArchived,
		withMetadata:    withMetadata,
		timeout:         timeout,
		client:          client,
	}

	// Listed here rather than in Import because plakar may miss an error
	// returned by Import before any record, and save an empty snapshot.
	g.repos, err = g.listRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing repositories of %s: %w", owner, err)
	}
	if len(g.repos) == 0 {
		// most likely a credential without access
		return nil, fmt.Errorf("no repository to back up for %s: check the credential's access and the include_* options", owner)
	}

	cacheDir := config["cache_dir"]
	keepCache := cacheDir != ""
	if cacheDir == "" {
		cacheDir, err = os.MkdirTemp("", "plakar-github-")
		if err != nil {
			return nil, err
		}
	} else {
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return nil, err
		}
	}

	g.cacheDir = cacheDir
	g.keepCache = keepCache
	return g, nil
}

// bearer returns the credential to authenticate API calls and git
// operations: the App installation token (refreshed as needed) when App
// auth is configured, the static token otherwise, or "" for anonymous
// access to public repositories.
func (g *GithubImporter) bearer(ctx context.Context) (string, error) {
	if g.app != nil {
		return g.app.currentToken(ctx)
	}
	return g.token, nil
}

func (g *GithubImporter) Root() string   { return "/" }
func (g *GithubImporter) Origin() string { return g.origin }
func (g *GithubImporter) Type() string   { return "github" }

// Flags asks plakar for a single pass. Without FLAG_STREAM it runs a second
// importer alongside, only to feed the progress display, which would fetch
// every repository twice and update the mirrors while they are being read.
func (g *GithubImporter) Flags() location.Flags { return location.FLAG_STREAM }

func (g *GithubImporter) Ping(ctx context.Context) error {
	if g.app != nil {
		_, err := g.apiRequest(ctx, "/installation/repositories?per_page=1")
		return err
	}
	if g.repo != "" {
		_, err := g.apiRequest(ctx, "/repos/"+url.PathEscape(g.owner)+"/"+url.PathEscape(g.repo))
		return err
	}
	if _, err := g.apiRequest(ctx, "/orgs/"+url.PathEscape(g.owner)); err != nil {
		if _, userErr := g.apiRequest(ctx, "/users/"+url.PathEscape(g.owner)); userErr != nil {
			return err
		}
	}
	return nil
}

func (g *GithubImporter) Close(ctx context.Context) error {
	if !g.keepCache {
		return os.RemoveAll(g.cacheDir)
	}
	return nil
}

func dirRecord(pathname string, modTime time.Time) *connectors.Record {
	return connectors.NewRecord(pathname, "", objects.FileInfo{
		Lname:    filepath.Base(pathname),
		Lmode:    os.ModeDir | 0o755,
		LmodTime: modTime,
	}, nil, nil)
}

func (g *GithubImporter) Import(ctx context.Context, records chan<- *connectors.Record, results <-chan *connectors.Result) error {
	defer close(records)

	now := time.Now()
	records <- dirRecord("/", now)
	if g.withMetadata {
		records <- dirRecord("/_metadata", now)
	}

	workers := g.opts.MaxConcurrency
	if workers < 1 {
		workers = 1
	}
	if workers > 4 {
		workers = 4
	}

	jobs := make(chan *Repository)
	var wg sync.WaitGroup
	var failed atomic.Int64
	var firstErr error
	var once sync.Once
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for repo := range jobs {
				if err := g.backupRepository(ctx, repo, records); err != nil {
					failed.Add(1)
					once.Do(func() { firstErr = err })
					records <- connectors.NewError("/"+repo.Name+".git", err)
				}
			}
		}()
	}

	for _, repo := range g.repos {
		select {
		case jobs <- repo:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}
	if n := failed.Load(); n == int64(len(g.repos)) {
		return fmt.Errorf("none of the %d repositories of %s could be updated: %w", n, g.owner, firstErr)
	}
	return nil
}

func (g *GithubImporter) backupRepository(ctx context.Context, repo *Repository, records chan<- *connectors.Record) error {
	dest := filepath.Join(g.cacheDir, repo.Name+".git")

	// serialize clone/fetch/walk of each repository between backups
	// running at the same time with the same cache_dir
	lock := flock.New(filepath.Join(g.cacheDir, "."+repo.Name+".flock"))
	lockCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	if _, err := lock.TryLockContext(lockCtx, time.Second); err != nil {
		return fmt.Errorf("locking the mirror of %s: %w", repo.FullName, err)
	}
	defer lock.Unlock()

	updateErr := g.mirror(ctx, repo, dest)
	removeLeftovers(dest)
	if updateErr != nil {
		// report it, but still back up the previous state if it's sound
		if ctx.Err() != nil || checkMirror(repo, dest) != nil {
			return updateErr
		}
		updateErr = fmt.Errorf("%w (backing up its previous state)", updateErr)
	}

	if g.withMetadata && len(repo.raw) > 0 {
		raw := repo.raw
		records <- connectors.NewRecord("/_metadata/"+repo.Name+".json", "", objects.FileInfo{
			Lname:    repo.Name + ".json",
			Lsize:    int64(len(raw)),
			Lmode:    0o644,
			LmodTime: time.Now(),
		}, nil, func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw)), nil
		})
	}

	prefix := "/" + repo.Name + ".git"
	err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		entrypath := prefix
		if path != dest {
			rel, err := filepath.Rel(dest, path)
			if err != nil {
				return err
			}
			entrypath = prefix + "/" + filepath.ToSlash(rel)
		}
		if walkErr != nil {
			records <- connectors.NewError(entrypath, walkErr)
			return nil
		}

		// not part of the repository state, and no ref can be named so
		if !d.IsDir() && strings.HasSuffix(path, ".lock") {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			records <- connectors.NewError(entrypath, err)
			return nil
		}

		fileinfo := objects.FileInfoFromStat(info)
		var open func() (io.ReadCloser, error)
		if info.Mode().IsRegular() {
			open = func() (io.ReadCloser, error) {
				return os.Open(path)
			}
			// plakar reads the content later, once the lock is released.
			// Objects never change, but refs, HEAD and config do: read
			// them now so that they match the objects being walked.
			if !strings.HasPrefix(entrypath, prefix+"/objects/") {
				content, err := os.ReadFile(path)
				if err != nil {
					records <- connectors.NewError(entrypath, err)
					return nil
				}
				open = func() (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(content)), nil
				}
			}
		}
		records <- connectors.NewRecord(entrypath, "", fileinfo, nil, open)
		return nil
	})
	if err != nil {
		return err
	}
	return updateErr
}

// mirror brings the bare mirror of repo in dest up to date, cloning it if
// there is none yet. A mirror that can't be updated, or that belongs to
// another repository, is only replaced once a fresh clone has succeeded.
func (g *GithubImporter) mirror(ctx context.Context, repo *Repository, dest string) error {
	var auth transport.AuthMethod
	if cred, err := g.bearer(ctx); err != nil {
		return err
	} else if cred != "" {
		auth = &githttp.BasicAuth{Username: "x-access-token", Password: cred}
	}

	fetchCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	if err := g.fetch(fetchCtx, repo, dest, auth); err == nil {
		return nil
	} else if fetchCtx.Err() != nil {
		return fmt.Errorf("updating %s: %w (see the timeout option)", repo.FullName, fetchCtx.Err())
	}

	fresh := dest + ".new"
	if err := os.RemoveAll(fresh); err != nil {
		return err
	}
	cloneCtx, cancel := context.WithTimeout(ctx, 4*g.timeout)
	defer cancel()
	err := g.clone(cloneCtx, repo, fresh, auth)
	if err != nil {
		os.RemoveAll(fresh)
		if cloneCtx.Err() != nil {
			err = fmt.Errorf("%w (see the timeout option)", cloneCtx.Err())
		}
		return fmt.Errorf("cloning %s: %w", repo.FullName, err)
	}

	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	return os.Rename(fresh, dest)
}

// clone creates a mirror in dest. A plain go-git clone would take an empty
// answer for a success, and refuse a repository without its default branch.
func (g *GithubImporter) clone(ctx context.Context, repo *Repository, dest string, auth transport.AuthMethod) error {
	created, err := git.PlainInit(dest, true)
	if err != nil {
		return err
	}
	if _, err := created.CreateRemote(&gitconfig.RemoteConfig{
		Name:   "origin",
		URLs:   []string{repo.CloneURL},
		Fetch:  []gitconfig.RefSpec{"+refs/*:refs/*"},
		Mirror: true,
	}); err != nil {
		return err
	}
	err = g.fetch(ctx, repo, dest, auth)
	if err == transport.ErrEmptyRemoteRepository {
		// keep it so that the repository still shows up in the
		// snapshot and can be recreated on restore
		return nil
	}
	return err
}

// fetch updates an existing mirror in place.
func (g *GithubImporter) fetch(ctx context.Context, repo *Repository, dest string, auth transport.AuthMethod) error {
	existing, err := openMirror(repo, dest)
	if err != nil {
		return err
	}
	before, err := listRefs(existing)
	if err != nil {
		return err
	}

	err = existing.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		// No leading "+", Force does the same: go-git doesn't recognize
		// the refs of a "+" refspec when pruning, and would delete all
		// of them before writing them again.
		RefSpecs: []gitconfig.RefSpec{"refs/*:refs/*"},
		Auth:     auth,
		Force:    true,
		Prune:    true,
		Tags:     git.AllTags,
	})
	if err == nil || err == git.NoErrAlreadyUpToDate {
		// go-git ignores some errors, whether the mirror is damaged or
		// the answer is empty, and moves the refs nonetheless
		err = checkMirror(repo, dest)
	}
	if err != nil {
		if restoreErr := restoreRefs(existing, dest, before); restoreErr != nil {
			return errors.Join(err, restoreErr, os.RemoveAll(dest))
		}
		return err
	}

	// a fetch doesn't move HEAD when the default branch changes
	if repo.DefaultBranch == "" {
		return nil
	}
	return existing.Storer.SetReference(plumbing.NewSymbolicReference(
		plumbing.HEAD, plumbing.NewBranchReferenceName(repo.DefaultBranch)))
}

func listRefs(repo *git.Repository) (map[plumbing.ReferenceName]*plumbing.Reference, error) {
	iter, err := repo.References()
	if err != nil {
		return nil, err
	}
	refs := map[plumbing.ReferenceName]*plumbing.Reference{}
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		refs[ref.Name()] = ref
		return nil
	})
	return refs, err
}

// restoreRefs undoes what a failed fetch did to the refs. The objects they
// lead to are still there, since nothing removes any.
func restoreRefs(repo *git.Repository, dest string, before map[plumbing.ReferenceName]*plumbing.Reference) error {
	after, err := listRefs(repo)
	if err != nil {
		return err
	}
	for name := range after {
		if before[name] == nil {
			if err := repo.Storer.RemoveReference(name); err != nil {
				return err
			}
		}
	}
	for name, ref := range before {
		if after[name] != nil && after[name].Strings() == ref.Strings() {
			continue
		}
		// feature/x leaves a directory where feature goes
		removeEmptyDirs(filepath.Join(dest, filepath.FromSlash(name.String())))
		if err := repo.Storer.SetReference(ref); err != nil {
			return err
		}
	}
	return nil
}

// removeEmptyDirs removes dir if it's a directory that holds no file.
func removeEmptyDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			removeEmptyDirs(filepath.Join(dir, entry.Name()))
		}
	}
	os.Remove(dir)
}

// removeLeftovers deletes the temporary files that go-git leaves in a mirror
// when it's interrupted.
func removeLeftovers(dest string) {
	for dir, prefix := range map[string]string{
		filepath.Join(dest, "objects", "pack"): "tmp_",
		dest:                                   "._packed-refs",
	} {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), prefix) {
				os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
}

// openMirror opens the mirror in dest, provided it is one of repo: the cache
// may be shared with another organization that has a repository of that name.
func openMirror(repo *Repository, dest string) (*git.Repository, error) {
	existing, err := git.PlainOpen(dest)
	if err != nil {
		return nil, err
	}
	remote, err := existing.Remote("origin")
	if err != nil {
		return nil, err
	}
	if urls := remote.Config().URLs; len(urls) == 0 || urls[0] != repo.CloneURL {
		return nil, fmt.Errorf("%s is not a mirror of %s", dest, repo.CloneURL)
	}
	return existing, nil
}

// checkMirror makes sure that the mirror of repo in dest is worth backing up:
// packs are intact, and every ref leads to an object. Looking for these makes
// go-git verify the indexes.
func checkMirror(repo *Repository, dest string) error {
	existing, err := openMirror(repo, dest)
	if err != nil {
		return err
	}

	packdir := filepath.Join(dest, "objects", "pack")
	entries, err := os.ReadDir(packdir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, "pack-") && strings.HasSuffix(name, ".pack") {
			if err := checkPack(filepath.Join(packdir, name)); err != nil {
				return err
			}
		}
	}

	refs, err := listRefs(existing)
	if err != nil {
		return err
	}
	for name, ref := range refs {
		if ref.Type() != plumbing.HashReference {
			continue
		}
		if err := existing.Storer.HasEncodedObject(ref.Hash()); err != nil {
			return fmt.Errorf("incomplete mirror, %s: %w", name, err)
		}
	}
	return nil
}

// checkPack verifies the SHA-1 that ends a pack and covers all that precedes.
func checkPack(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	digest := sha1.New()
	if _, err := io.CopyN(digest, f, max(info.Size()-sha1.Size, 0)); err != nil {
		return err
	}
	trailer, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if !bytes.Equal(trailer, digest.Sum(nil)) {
		return fmt.Errorf("%s is damaged", path)
	}
	return nil
}
