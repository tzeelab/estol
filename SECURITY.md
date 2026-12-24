# Security

Supported: the latest release (until the first release, the `main` branch).

Report a vulnerability through GitHub's private vulnerability reporting
(Security tab, "Report a vulnerability", or directly
https://github.com/tzeelab/estol/security/advisories/new). Please do not open a public issue for it.

In scope:
- estol running commands it was not asked to run, or reading or writing outside its own state;
- a service published on an address other than 127.0.0.1;
- a way around the checks that refuse a world-writable profile or a daemon that is not local.

Out of scope, and described in [docs/usage.md](docs/usage.md#security):
- a profile you chose to run: `migrate` and `after_ready` commands in `.estol.json` run on your machine with your rights, like a Makefile;
- the docker daemon itself, and the throw-away database passwords (`admin`/`admin`, `root`/`root`), which are visible in `docker inspect`.
