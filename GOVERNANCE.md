# Governance

## Who decides

This project has one maintainer, listed in [MAINTAINERS.md](MAINTAINERS.md).
The maintainer reviews and merges changes, cuts releases, and decides design
proposals.

## How a change lands

- Every change lands through a pull request to `main`. That includes the
  maintainer's own changes. Nobody pushes directly to `main`.
- A PR merges only when CI is green. Branch protection on `main` requires the
  CI checks to pass.
- With one maintainer, the author and the reviewer are often the same person.
  CI is the independent check until there is a second maintainer.

## Design proposals

Significant design changes are written up as a proposal in
[`docs/design/`](docs/design/README.md), in public, before the code.

- Copy [`docs/design/0000-template.md`](docs/design/0000-template.md) to
  `docs/design/NNNN-short-name.md`. `NNNN` is the next unused number.
- Open a PR that adds the proposal. Discussion happens on that PR.
- The maintainer merges it with its status set to `Accepted` or `Rejected`.
  Rejected proposals stay in the repository, so the reasoning is kept.
- Implementation PRs link to the proposal.

A bug fix or a small change does not need a proposal. Open an issue or a PR.

## Adding a second maintainer

The path is sustained, reviewed contribution: a record of PRs that shows good
judgement about this project's core rule, that an `Error` is not a `Fail`. The
maintainer proposes the new maintainer in a PR to [MAINTAINERS.md](MAINTAINERS.md).

When there is a second maintainer:

- They become a second code owner in [`.github/CODEOWNERS`](.github/CODEOWNERS)
  for the paths where a mistake is hardest to reverse: `/runners/`,
  `/.github/workflows/`, `/pkg/contract/` and `/api/`.
- A change to those paths then needs approval from a code owner who did not
  write it.

Until then, the second code owner is pending a second maintainer.

## Changing this document

Change it through a PR, like any other change.
