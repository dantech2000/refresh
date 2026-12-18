# CLAUDE.md

What the checks of this repo cannot tell you. Everything else fails a test
or a lint with a message that says what to do.

## Scope

`refresh` is a Go CLI that keeps Amazon EKS clusters up to date: `status`,
`cluster upgrade-check`, `nodegroup update`, `addon update`, `cluster
upgrade`, `cluster rollback`, plus reads, `nodegroup scale`, contexts, and an
experimental TUI.

Features that compete with eksctl, k9s, or Kubecost were removed on purpose:
cost estimation, utilization tables, `cluster diff`, a standalone PDB command.
Do not add them again.

`CONTRACT.md` is the public interface: commands, flags, env vars, documents,
exit codes. Do not change any of them without the owner's sign-off. Where the
contract is silent, do what kubectl, gh, eksctl, and the AWS CLI do.

## Checks

`task dev:full` runs everything CI runs; `task --list` shows the rest.
`task test:kwok` runs the Kubernetes checks against a real control plane
(KWOK); CI runs it nightly only. `task test:emulator` runs the binary
against AWS Emulator, a local AWS built from the AWS API models (local
only, not in CI; Docker on macOS). Its data is invented: hold a check to
what it seeded, and skip a gap of the emulator with `skipKnown`.
`task run:sim -- <args>` runs the binary against a fake fleet, with no
account.

When a check fails, fix the code. Do not edit an `imports_test.go`, a pinned
command list, or `test/conventions` to make a change pass.

## Code map

- `internal/domain` holds comparable resource identities and Kubernetes
  versions. It uses only the standard library.
- `internal/fleet/reads.go` defines the data each view requests. Callers
  choose when to use a fresh fetcher. The background sweep skips AMI age,
  compute details and update history.
- `internal/tui/state/change.go` defines the four actions the UI can
  propose. The backend builds the same change requests as the CLI.
- `internal/view/columns.go` identifies columns independently of their
  headings. The order passed to `FitColumns` determines which columns
  disappear first.
- `//exhaustive:enforce` marks switches over internal decisions checked
  by lint. AWS status values can expand independently of a release.

## Design rules that no check holds

- A partial result is never a success. A read that fails becomes a failure
  in the document, and the command exits 4.
- A status or an outcome is a named type, never a parsed string.
- No package-level mutable state. Pass dependencies in.
- One retry layer: the SDK retryer of `awsx`. Do not wrap a call in your own
  retry. Page with `awsx.ListAll`.
- Gate policy lives in `health.Gate`, and a roll is assembled in `change`.
  A command supplies input and prints the result. The CLI and the TUI are
  front ends of the same `change.Run`.
- A command fetches once (`fleet.Fetch`); every view and check reads that
  snapshot. Unknown is never the zero value.
- A changing command never takes its cluster from the kubeconfig, also with
  `--dry-run`.
- A project rule of its own needs a past bug. Otherwise follow the published
  Go guides.

## Tests

- Model a read command on `internal/cmd/addon/list.go` and a changing
  command on `internal/cmd/nodegroup/scale.go`.
- Whole-command tests run the real root command against the fake AWS
  (`cmdtest.NewFake`). There are no mocks of the AWS interfaces.
- A golden file or a parity trace that changes is a behaviour that changed.
  Rewrite it with `-update`, read the diff, and say in the commit what
  caused it.
- A new safety behaviour gets a parity scenario (`test/parity/README.md`).
  A change to a rule of `internal/health/pdbs.go`, or to how `kubetest`
  renders an object, gets a KWOK scenario (`test/kwok`).
- A change to a command, a flag, or a document type needs `task docs:gen`,
  and the hand-written page in `docs/` when the behaviour is described there.

## Elsewhere

Issues live in Linear, team `REF`. Commits are Conventional Commits:
release-please builds the release from them.
