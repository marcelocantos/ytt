# Independent branch review, 2026-11-25

Reviewed `filler/frontier-2026-11-25` against local `master`, merge base
`22ef70a540501432c3be52afb6c9e1402d4bc74c`. The worktree was clean at entry.
The maker commits are `510a74a`, `7956437`, `dc2c95d`, `fcb2e25`, and
`96eac33`. No maker commits were rewritten.

## Verdicts and undo evidence

All focused checks used `GOWORK=off`, a private HOME, the default shared Go
caches, `GOFLAGS=-p=2`, `GOMAXPROCS=2`, and no live broker. Commands ran
through Pueue's unchanged `default` group. For the table below, each named
Go test ran as `nice go test -count=1 -v -run '<test names>' .`.
Each temporary production mutation was restored byte-for-byte in a
`finally` block. Restored focused checks passed.

| Target | Verdict | Decisive evidence |
| --- | --- | --- |
| 🎯T20.6 | Confirmed for the stated configuration guard. | Pueue 1573: clearing only `SandboxMode` fails `TestGrokSynopsisStripsWriteAndShellTools` with `sandbox="" approval="never"`. Pueue 1575/1577: restored configuration and `TestDisallowToolsRefusesGrokSessionBeforeTransport` pass. |
| 🎯T31 | Not achieved; reopened to converging. | Pueue 1575/1577: replacing only `parseSynopsisReply` with the actual pre-`b235903` function makes all four `TestCmdSynopsisReplyReplay` cases fail. The progress case writes `preparing-synopsis.md`; invalid cases exit 0 and write files. Restored cases pass. The fixture is a reconstruction, not an original captured reply. No live Grok call or capacity measurement exists for the live criterion. |
| 🎯T38 | Local ratchet confirmed; full target not achieved and reopened. | Pueue 1575/1577: `TestBuiltBinaryHasNoKeychainShellOut` rejects both literals in production source at line 45. Assembling both literals from split source strings bypasses that source scan and fails at line 77 with `ytt binary contains find-generic-password` and `ytt binary contains add-generic-password`. Restored test passes. Its installed-binary criterion was not checked under this brief. |
| 🎯T30 | Test repaired; full target not achieved. | Pueue 1575/1577: restoring the old `findSynopsis` fails with `duplicate synopsis indexed quietly: <nil>` and `two synopses were treated as analyzed`. The second-synopsis regression now supplies a usable contract. Removing only its production guard reaches `synopsis resolved a provider for a directory that already has one`, rather than an unrelated missing-contract error. Restored tests pass. Live corpus cleanup remains unresolved. |
| 🎯T20.10 | Repaired and achieved locally. | Pueue 1578: `TestBundledLaunchdTemplatesHaveNoPersonalInputs` fails on both original plists with `bundled scheduler contains personal home or playlist inputs`. Pueue 1580: both pass after replacing the personal inputs with explicit placeholders. ENT-010 is closed with this evidence. |

The read-only policy already existed before the maker's changes.
The new configuration seam guards that shipped policy; it does not itself
implement a sandbox. The linked Claudia v0.76.0 source maps the policy to
read-only tools in `omp/sidecar.go` and `sidecar/coding.ts`, which excludes
Write and Bash. Replacing the obsolete DisallowTools requirement with this
policy preserves the intended restriction. No live prompt-injection journey
was run. The explicit exception is this brief's offline-only scope; the
tests establish configuration and local CLI behavior, not live provider
behavior.

The first parser experiment (Pueue 1573) accidentally removed adjacent
validation helpers and failed to compile; that is not behavioral evidence.
The corrected experiment in 1575 uses only the previous parser function.
Pueue 1576 reached the strengthened T30 tripwire but its scratch driver had a
final-call error; the successful restored check is in 1577.

## Full gate

The required gate is `GOWORK=off nice make test && make vet lint`, using
the private HOME, shared caches, two Go workers, and a Bash 3.2 PATH shim.
It ran once as Pueue 1584, then was observed with `pueue wait 1584`.
The job exited 0:

```text
go test ./... -count=1 -race
ok  github.com/marcelocantos/ytt  14.648s
bats scripts/playlist-ingest/tests/
1..102
ok 102 a vanished cursor re-bootstraps across separate scheduled jobs
go vet ./...
```

All 102 Bats cases passed, and vet and the silent gofmt lint check passed.
The final SHA-256 hashes of `main.go`, `index.go`, and `synopsis.go`
match the maker's tip `96eac33`; none of the undo mutations remains.

Pueue 1582 passed vet/lint only: argument serialization dropped the shell
grouping and never invoked `make test`. It is not full-suite evidence.
The corrected scratch wrapper contains the exact gate expression.

## Local commits

- `9ef7057`: reopen 🎯T31 for unmet live acceptance.
- `e962135`: make 🎯T30's regression reach provider resolution on undo.
- `bad31e7`: complete 🎯T20.10's template boundary and record 🎯T38's
  pending installed-binary criterion.
- The commit containing this report records the final independent evidence.

## Remaining frontier and scope

- 🎯T15: skipped. Queue/processed/junk/UC-channel regressions already exist;
  the remaining criteria require owner Takeout data, personal channel
  configuration, and the live processed set.
- 🎯T20.7: skipped. Its acceptance requires a successful remote CI
  vulnerability scan. Remote advisory access and CI execution are outside
  this brief's network and Ship permissions.
- 🎯T30: skipped the live duplicate inventory and selection of which
  reading survives. No live knowledge-base scan was performed.
- 🎯T31: skipped the live Grok/captured-response criteria.
- 🎯T38: skipped inspection of the installed Homebrew binary.
- 🎯T55 and 🎯T57: left unchanged for the owner, as requested.

No installed ytt binary, launchd configuration or job, live ingest data,
Keychain, physical device, or remote provider was touched. No subagents,
push, pull request, release, installation, deployment, or service restart
was used. All changes remain on this local worktree branch.
