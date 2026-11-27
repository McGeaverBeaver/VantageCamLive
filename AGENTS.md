# Notes for coding agents

- **CI workflows:** follow the CI rule in [CONTRIBUTING.md](CONTRIBUTING.md#ci-rule-cancel-superseded-runs-publish-only-the-newest-commit).
  Every workflow gets the `concurrency` block shown there (cancel superseded
  runs, never cancel tag builds), and anything that publishes a moving tag such
  as `latest` must first check that its commit is still the branch head.
- **Tests:** `python3 -m unittest discover -s tests` (stdlib only, no setup).
