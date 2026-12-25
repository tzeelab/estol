# Contributing

estol is one Go package that uses only the standard library. Please keep it that way.

Before a pull request:

```sh
gofmt -l .                 # prints nothing
go vet ./... && go vet -tags docker ./...
go test -count=1 ./...
```

A change in behaviour needs a unit test that fails without it.

The docker tests need a real daemon and a few images already pulled (estol never pulls):

```sh
for i in postgres:16-alpine redis:7-alpine postgres:16 mysql:8.4 memcached:alpine; do docker pull $i; done
go test -tags docker -count=1 -timeout 15m ./...
```

They create only leases of the profiles `selftest` and `selftest-b` and remove them. Say in the pull request which daemon you ran them on.
They were developed on macOS with a dedicated colima VM. The "docker" workflow runs them on an Ubuntu runner (best effort: it may fail without failing the build); it was started by hand six times: the first run failed a timing test (fixed since) and still showed green, so read the log; the next five passed, with four heavy-service tests skipped for lack of images. The pool tests added a fifth skip (Kafka as a warm lease), and the workflow allows five. It is set to run nightly.

Names: the docker labels (`agentbed.*`), the image repository (`agentbed-golden/`), the container prefix (`agentbed-`), the
colima profile and the state directory keep the tool's first name on purpose, because older leases and images are found by
them. See "Names you will see in docker" in `docs/usage.md` before renaming any of them.

## The project page

`site/` is a static page (no build step; fonts and logo are in `site/fonts` and `site/brand`). Every number on it must come from `docs/benchmarks.md`, `docs/services.md` or the README: `python3 scripts/check_site.py` fails when one does not, and CI runs it. The page is published with the manual `pages` workflow (main branch only) once GitHub Pages is enabled for the repository.
