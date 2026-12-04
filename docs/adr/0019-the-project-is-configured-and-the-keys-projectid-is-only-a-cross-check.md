# ADR 0019: The Project Is Configured, and the Key's `projectId` Is Only a Cross-Check

## Status

Accepted. Date: 2026-12-04. Amends [ADR 0005](0005-the-operator-serves-one-project-in-one-region.md)
D1 and D7 and [ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md) D3 and
D4; the superseded wording is struck through in place there.

Implemented: the operator takes its project from `--stackit-project-id` / `STACKIT_PROJECT_ID`,
which the chart fills from `stackit.serviceAccountKey.projectIdKey`, a key in the same Secret as the
service-account key. The key file's own `projectId` is optional: used when no project is configured,
cross-checked when one is. Not yet verified against a running cluster.

## Context

[ADR 0005](0005-the-operator-serves-one-project-in-one-region.md) D1 bound a deployment to the
`projectId` field of its service-account key and deliberately offered no project setting. That rule
rested on an assumption nobody had checked: that a STACKIT key document carries a `projectId`.

It is not part of the key document as STACKIT's own SDK models it. The create-key response model
lists `active`, `createdAt`, `credentials`, `id`, `keyAlgorithm`, `keyOrigin`, `keyType`,
`publicKey` and `validUntil`, and no `projectId`, both in the current generated client and in the
legacy one it replaced. The field arrived as an undocumented extra in the API response, which the
current client keeps as an unknown property and which the STACKIT Terraform provider writes out
unchanged as the key's JSON.

On 2026-12-04 keys created through that provider no longer carried it. This was observed on two
clusters of one installation the same day. A freshly bootstrapped cluster crash-looped at startup
with "has no projectId field". On a second cluster the rotated key was rejected by the running
process's reload, which kept working on the old key in memory and would have crash-looped at its
next restart. Keys created earlier still carry the field, and operators started on them run normally.
That STACKIT stopped returning the field server-side is a conclusion from those observations, not a
statement from STACKIT: no changelog entry was found, and whether keys created through the portal or
the CLI ever carried it was not checked.

So the operator depended on a field the provider never promised, and lost it. The one alternative
that keeps the rule unchanged is to put the field back into the key file in whatever tooling creates
the key. That changes the provider's credential object into something only this operator expects,
and every other way of creating a key would still produce one the operator refuses.

[ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md) rejected an explicit
project setting on the ground that "no admin is going to copy the `projectId` out of the key file into
a second field". That ground has gone: the key no longer has the first field, so the setting is not a
copy any more but the only source.

## Decision

**D1 — The project is configuration.** `--stackit-project-id` / `STACKIT_PROJECT_ID` names the project
the deployment serves. The chart sets it from `stackit.serviceAccountKey.projectIdKey`, a key in the
Secret named by `stackit.serviceAccountKey.secretName`, so the project travels with the key that
works in it.

| Setting | Value |
|---|---|
| `stackit.serviceAccountKey.projectIdKey` | `""` &nbsp;`# default` — take the project from the key file |
| `stackit.serviceAccountKey.projectIdKey` | `project-id` &nbsp;`# example` |

**D2 — Without a configured project, the key's own `projectId` is used.** A deployment that sets
nothing behaves exactly as before. With neither a configured project nor a `projectId` in the key,
startup aborts, as [ADR 0005](0005-the-operator-serves-one-project-in-one-region.md) D7 requires.

**D3 — A key that names a different project than the configured one is refused, never adopted.** At
startup this is a startup failure. On reload it is a definitive rejection under
[ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md) D3 and D6. The
configured project is never overridden by the key.

**D4 — A reload candidate is held to the rule the process started under.** With a configured project,
a candidate without a `projectId` belongs to that project and goes through the rest of the proof in
[ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md) D3 unchanged. Without
one, a candidate without a `projectId` is a definitive rejection, because the next start would refuse
it under D2. A reload never accepts a key that the next restart would crash-loop on.

**D5 — The configured project is read once, at start.** [ADR 0005](0005-the-operator-serves-one-project-in-one-region.md)
D8 is unchanged: changing the project id in the Secret takes effect on the next restart, and the key
remains the only input re-read at runtime.

## Consequences

A deployment that configures its project closes the gap [ADR 0005](0005-the-operator-serves-one-project-in-one-region.md)
recorded as "nothing pins the project". A key for another project that carries its `projectId` is
refused at every start, not only during the lifetime of one process. A foreign key without the field
is still not detected, because there is nothing in it to compare.

A deployment that configures nothing keeps the old behaviour, and with it the old dependency. Its
next key rotation may deliver a key without the field. Under D4 the running process rejects that key
and raises `StackitS3SaKeyReloadFailing`, and it keeps working on the old key until that key expires
or the pod restarts, which then crash-loops. Such a deployment has to set `projectIdKey` before or
together with its first rotation to a key without the field.

The project id now has to be written into the key's Secret by whatever creates the key. When the
chart value is set and the Secret lacks that key, the pod does not start
(`CreateContainerConfigError`). That is loud, but the Secret has to change before the chart value
does.

## Alternatives Considered

**Write `projectId` into the key file in the tooling that creates the key.** This is the cheapest fix
and needs no release. Rejected: it turns the provider's credential object into a local variant only
this operator understands, every key created another way still fails, and the operator keeps
depending on a field the provider has shown it will not keep.

**Derive the project from the provider at runtime.** Not pursued. No way for a service-account token
to learn its own project was found. A service account can also hold roles in several projects, which
would make any such answer ambiguous. Whether an endpoint for this exists was not verified.

**Require the configured project and drop the key's field entirely.** Rejected: every existing
installation would break on upgrade while its keys still carry a correct `projectId`. Kept as a
cross-check, the field also detects a wrong key at startup, which it could not do as the only
source.

**A plain Helm value instead of a key in the Secret.** Not taken. The project id is not secret, but
it belongs to the key: whatever creates the key knows the project, and keeping both in one Secret
means a key and its project are replaced together. A GitOps repository also does not have to carry a
per-cluster project id. A plain value can be added later without contradicting this record.

## Residual risks

A deployment that configures no project depends on the key's undocumented `projectId` exactly as
before, and a routine rotation can take it down at the next restart. The reload rejection and its
alert are the only warning.

A foreign key without a `projectId` is not caught by D3, and on reload it is probably not caught at
all. The proving call of [ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md)
D3 is the Object Storage service-status read, and that read answered `200` for real projects outside
a key's reach when it was measured on 2026-08-25. So such a candidate is likely swapped in, and the
calls that follow fail with `403`. The 2026-06-30 cross-project measurements of
[ADR 0005](0005-the-operator-serves-one-project-in-one-region.md) found that for listing, creating
and deleting buckets. The fleet is then held by
[ADR 0013](0013-a-provider-outage-is-held-fleet-wide.md) until the right key is back. The process
never adopts the key's project, because the key names none. Before keys lost the field, the same
candidate was refused by the `projectId` comparison. That this is what happens end to end was
reasoned from those measurements, not tested.

**Not verified.** That the field was removed server-side by STACKIT rather than by something between
the API and the Terraform provider. Whether keys created through the portal or the CLI ever carried
it. The behaviour of this change on a live cluster; the startup, reload and chart paths are covered
offline only.

## References

* [ADR 0005](0005-the-operator-serves-one-project-in-one-region.md) — the one-project binding this
  record changes the source of
* [ADR 0016](0016-the-service-account-key-is-reloaded-only-after-it-is-proven.md) — the reload proof
  and the project guardrail this record makes survive a restart
* [ADR 0015](0015-a-provisioned-bucket-is-never-re-created-implicitly.md) — still the protection for a
  deployment that configures no project
* [docs/operations/configuration.md](../operations/configuration.md) — the setting and when it takes
  effect
* [docs/operations/credentials.md](../operations/credentials.md) — supplying the key and the project
  id together
* [docs/security/tenancy-and-isolation.md](../security/tenancy-and-isolation.md) — what the binding
  defends against
