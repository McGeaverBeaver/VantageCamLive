# Contributing to VantageCamLive

## CI rule: cancel superseded runs, publish only the newest commit

Every workflow in `.github/workflows/` follows this rule, so runners never spend
time on code that is about to be replaced. New workflows must follow it too.

1. **Cancel superseded runs.** Each workflow starts with:

   ```yaml
   concurrency:
     group: ${{ github.workflow }}-${{ github.ref }}
     cancel-in-progress: ${{ !startsWith(github.ref, 'refs/tags/') }}
   ```

   A newer run for the same workflow and branch (or PR, whose ref is
   `refs/pull/<n>/merge`) cancels the older run that is still going.
   Keep `github.workflow` in the group so two different workflows on the same
   branch never cancel each other.

2. **Never cancel tag or release builds.** `cancel-in-progress` is false for
   `refs/tags/*`, so every `vX.Y.Z` tag finishes and publishes its version tags.
   Tag builds never move `latest` or `latest-arm64`.

3. **Only the newest commit publishes moving tags.** A job that pushes
   `latest` (or any other tag that is meant to follow a branch) first checks
   that its commit is still the head of that branch and skips publishing if it
   is not (see the `head-check` job in `docker-build.yml`). That stops a re-run
   of an old run, or a run that waited while the branch moved on, from rolling
   `latest` back. `build.sh` applies the same check: from an out-of-date
   checkout it still pushes `<sha>` tags but leaves `latest` alone.

4. **Every run builds the full tree at its commit.** Images are built from the
   whole checkout (`context: .`); the build cache only reuses layers whose inputs
   are identical. No workflow publishes partial or incremental artifacts, so
   skipping an older run loses nothing: the newer run contains all of it. A new
   workflow must keep this true. If it ever needs to publish something built
   from a diff, it must not use `cancel-in-progress`.

Retrying: re-run the **newest** run of a branch. Re-running an older one
cancels the newest run (they share the concurrency group) and then skips
itself because its commit is no longer the head; push again or start the
workflow by hand if that happens.

## Tests

```bash
python3 -m unittest discover -s tests
```

The `Tests` workflow runs the same checks on every pull request and on pushes
to `main`.
