# Production deployment

`go test ./...` and `go build` run on GitHub Actions, not on the production host.
The `predeploy-test` check (`.github/workflows/predeploy-test.yml`) runs them on
the committed tree, without refreshing the model catalogs.

## Pull requests

`predeploy-test` is the check that gates a pull request. Woodpecker does not run
pull request pipelines. `pr-test-build` only compiles, against refreshed model
catalogs, and does not replace `predeploy-test`.

## Deployment

`.woodpecker/deploy.yml` runs `wait-for-github-check.sh` before `deploy.sh`. The
gate passes only when the `predeploy-test` job succeeded in the latest `push` run
on `main` for the exact commit being deployed. A pull request run does not count,
because it tests the merge result rather than the commit.

Everything else blocks the deployment:

- any conclusion other than `success`;
- no matching run within 5 minutes;
- no result within 30 minutes;
- any GitHub API error, including the rate limit.

The gate calls the public API without credentials, which allows 60 requests per
hour per IP address. One wait uses at most about 32.

To retry a blocked deployment, re-run `predeploy-test` on GitHub if it did not
pass, then restart the Woodpecker pipeline or trigger it manually on `main`.

Test the gate with `python3 ops/woodpecker/wait_for_github_check_test.py`.
