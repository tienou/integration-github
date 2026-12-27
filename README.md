# Plakar GitHub integration

A [Plakar](https://github.com/PlakarKorp/plakar) source connector (importer)
that backs up all repositories of a GitHub organization or user — or a single
repository — into a Kloset store.

Each repository is captured as a **bare git mirror** (`<repo>.git/`): the full
history, every branch, tag and ref. The repository's GitHub API metadata is
also stored as JSON under `_metadata/<repo>.json`.

Pure Go (built on [go-git](https://github.com/go-git/go-git)) — no `git`
binary required at runtime. Works with github.com and GitHub Enterprise
Server.

## Locations

```
github://<org>            all repositories of an org or user
github://<org>/<repo>     a single repository
```

## Configuration

| Key                | Default                  | Description                                          |
|--------------------|--------------------------|------------------------------------------------------|
| `app_id`           |                          | GitHub App ID — enables App authentication           |
| `private_key`      |                          | path to the App's private key (PEM), or the key      |
| `private_key_pem`  |                          | the key too, but `plakar source show` displays it    |
| `installation_id`  | auto-discovered          | App installation id, if you want to pin it           |
| `token`            | `$GITHUB_TOKEN`          | static token (PAT); ignored when `app_id` is set     |
| `api_url`          | `https://api.github.com` | `https://<host>/api/v3` for GitHub Enterprise Server |
| `cache_dir`        | throwaway temp dir       | persistent mirror cache, enables incremental fetches |
| `include_forks`    | `true`                   | include forked repositories                          |
| `include_archived` | `true`                   | include archived repositories                        |
| `metadata`         | `true`                   | dump per-repo API metadata JSON                      |
| `timeout`          | `1h`                     | longest time to update a repository, ×4 to clone it  |

### GitHub App authentication (recommended for organizations)

App credentials belong to the organization instead of a person: no yearly
token expiry, revocable from the org settings, auditable, and scoped to
read-only permissions. This is how commercial GitHub backup products
authenticate. Setup:

1. Org **Settings → Developer settings → GitHub Apps → New GitHub App**
   - Name e.g. `plakar-backup`, any homepage URL, **disable Webhook**
   - Repository permissions: **Contents: Read-only** and
     **Metadata: Read-only** — nothing else
2. After creation, note the **App ID** and **Generate a private key**
   (downloads a `.pem` file)
3. **Install App** on your organization, on *All repositories*
4. Configure the source:

```sh
plakar source add myorg github://MY_ORG \
    app_id=123456 \
    private_key=/etc/plakar/plakar-backup.pem \
    cache_dir=/var/cache/plakar-github
```

The connector generates a short-lived JWT from the key, exchanges it for
an installation token (valid one hour) and refreshes it automatically
during long backups. With App auth, the backed-up repository list is the
exact set of repositories the installation grants access to.

### Static token (PAT)

For quick setups and personal accounts: a fine-grained PAT with
**Contents: read** and **Metadata: read** (or a classic PAT with the
`repo` scope), passed as `token=`. Omit entirely for public repositories.
The private repositories of a personal account are only listed with a token
of its owner.

## Usage

```sh
# register the source once
plakar source add myorg github://MY_ORG \
    token=github_pat_XXXX \
    cache_dir=/var/cache/plakar-github

# back up
plakar at /path/to/kloset backup @myorg

# or ad hoc, without a configured source
plakar at /path/to/kloset backup -o token=github_pat_XXXX github://MY_ORG
```

### Restoring

`plakar restore` writes the bare mirrors back to disk; push one to recreate a
repository:

```sh
plakar at /path/to/kloset restore -to /tmp/restore <snapshot>
cd /tmp/restore/myrepo.git
git push https://github.com/MY_ORG/myrepo.git 'refs/heads/*:refs/heads/*' 'refs/tags/*:refs/tags/*'
```

`git push --mirror` works too with other servers, but GitHub rejects the
`refs/pull/*` refs that a mirror contains.

### Failures

A repository that can't be updated is reported as an error on `/<repo>.git`.
The snapshot then holds its previous state if there is a sound mirror in
`cache_dir`, or nothing of it; the other repositories are backed up as usual.
Plakar prints `backup completed with N errors` but **exits with status 0**, so
check its output if you run it from a script. A repository the credential no
longer gives access to isn't listed, hence not reported: compare the number of
repositories too, and try a restore from time to time.

The backup fails, and leaves no snapshot, when repositories can't be listed,
when there are none, and when none could be updated, even if `cache_dir` holds
their previous state. Failed requests aren't retried. If a huge repository
can't be cloned within four hours, raise `timeout`.

### What is not included

Git LFS objects, wikis, issues, pull request discussions and release assets.

## Build and install

```sh
make            # builds the github-importer binary
make test       # needs git, to serve the test repositories
make install    # packages with `plakar pkg create` and installs with `plakar pkg add`

# plakar >= v1.1.5 only installs signed packages unless told otherwise
make install ADDFLAGS=-allow-unsigned
```

Requires Go ≥ 1.26 and Plakar ≥ v1.1.x (plugin API v1.1.0).

## Implementation notes

- With a persistent `cache_dir`, each run only fetches new git objects
  (`refs/*:refs/*`, forced, pruned), so backups after the first one are
  fast and cheap.
- The connector asks Plakar for a single pass (`FLAG_STREAM`), so the
  progress display has no totals. A per-repository file lock serializes
  backups that share a `cache_dir`.
- Use one `cache_dir` per organization: two repositories of the same name
  would otherwise replace each other in the cache and be cloned again on
  every run.
- `cache_dir` holds unencrypted copies of the repositories, including those
  since deleted from GitHub: protect it, and empty it at will.
- After each update, the checksums of the packs are verified and every ref must
  lead to an object, otherwise the repository is cloned again. The history
  itself isn't walked: run `git fsck` on what you restore. Mirrors made by
  v0.2.0 may lack objects, so empty `cache_dir` when upgrading from it.
- Without `cache_dir`, mirrors go to a `plakar-github-*` directory in
  `$TMPDIR`, that remains if the backup is killed.
- go-git's transient files (`tmp_pack_*`, `*.lock`) are excluded from
  snapshots, and the former are deleted from the cache.
- Empty repositories are kept as empty bare repos so they still appear in
  the snapshot.

## Roadmap

- optional issues / pull requests / releases metadata dumps
- exporter (restore by pushing mirrors back to GitHub directly)

## License

ISC — see [LICENSE](LICENSE).
