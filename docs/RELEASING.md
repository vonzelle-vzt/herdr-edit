# Releasing herdr-edit

A release here is not finished when the tag exists. Two other repositories read this editor's
files and exit codes, and the copy of the binary on your own `PATH` goes stale the moment the
merge lands. This is the list, in order.

## 1. Before merging

- [ ] `make test` and `go vet ./...` pass locally.
- [ ] The pull request targets this fork: `gh pr create --repo vonzelle-vzt/herdr-edit --base main`.
- [ ] For a minor or major bump, `internal/version/version.go` is edited in the pushed commit.
      Otherwise the workflow bumps the patch itself.
- [ ] If the change alters what a consumer sees (an exit code, a field in `--capabilities`,
      `active.json`, `debug-session.json`, a request file), the handoff section of
      [`README.md`](../README.md) and of `CLAUDE.md` says so, and the downstream issues below are
      linked from the pull request.
- [ ] Licence and notices travel with the code: `LICENSE` keeps upstream's copyright line and
      ours, and `NOTICE` matches `langconf.SourceVersion` if the language data was regenerated.
- [ ] README images still show the interface as it is. Replace a capture only when the screen it
      shows has changed, and only with a real capture.

## 2. Merge and release

- [ ] Merge to `main`. The release workflow tags `v<x.y.z>`, builds the archives, publishes the
      GitHub Release and commits `Formula/herdr-edit.rb` back to this repository.
- [ ] The workflow run is green. A red run that still published is possible; check that the
      Release exists and the formula's version and checksums changed.
- [ ] The README's links and images load on the published repository page.

## 3. Your own machine

- [ ] `git pull`, then rebuild whatever is first on `PATH`
      (`go build -o ~/.local/bin/herdr-edit .`). A source build never updates itself.
- [ ] `brew upgrade herdr-edit` if a Homebrew copy is installed, so the shadowed copy is not
      a version behind.
- [ ] `herdr-edit --version` prints the new version.

## 4. Downstream

- [ ] **vzt-orca-flow** — run its herdr-edit contract check against the new binary, with
      `VZT_REQUIRE_HERDR_EDIT=1` and `VZT_HERDR_EDIT` pointing at it so the check cannot skip.
      Tracked in [vzt-orca-flow#2](https://github.com/vonzelle-vzt/vzt-orca-flow/issues/2).
- [ ] **herdr-extensions** — `herdr-extensions doctor` reports the binary on `PATH` as current,
      and the Review and Debug panels handle every exit code the editor can return.
      Tracked in [herdr-extensions#3](https://github.com/vonzelle-vzt/herdr-extensions/issues/3).
- [ ] In a herdr pane: `Esc s` saves, a `path:line` handed over from the Review panel opens in
      the editor on the right project, and a file from another project is refused with exit 3.

## 5. When herdr itself is upgraded

The editor is tested against the herdr version installed at the time. After upgrading herdr:

- [ ] `Esc` followed by a key still reaches the editor (herdr 0.9.2 broke this; 0.9.3 fixed it).
- [ ] Print `PATH` from a plugin pane. `internal/toolpath` exists because that `PATH` has been
      `/usr/bin:/bin:/usr/sbin:/sbin`; if it has changed, the fallbacks are still harmless.
- [ ] The file handoff and the sidebar width behave as before.
