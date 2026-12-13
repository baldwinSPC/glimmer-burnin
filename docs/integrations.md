# Provisioning and DCIM integrations

`burnin integrate <target>` turns a **terminal envelope** into the calls a
provisioning or DCIM system understands. It is a client of the
[envelope contract](sinks.md), not part of the operator: it imports
`pkg/contract` and the standard library, adds no dependency, and runs wherever
you can read envelopes — a bare-metal provisioning host, a CI job, a CronJob.

```
burnin integrate netbox --url https://netbox.example.com \
    --credential-file /etc/burnin/netbox-token  results/
```

| Target | Writes | Optional |
|---|---|---|
| `netbox` | device custom fields `burnin_verdict`, `burnin_run_uid`, `burnin_at` | `--status-passed`/`--status-failed` (device status slug), `--journal` |
| `nautobot` | the same custom fields | `--status-passed`/`--status-failed` (Status name, e.g. `Active`), `--journal` (a device note) |
| `maas` | exactly one tag of `burnin-passed`, `-failed`, `-inconclusive`, `-measured` | `--mark-broken` on a failed machine |
| `ironic` | node `extra` keys `burnin_verdict`, `burnin_run_uid`, `burnin_at` | `--maintenance`: hold every node that has not Passed |
| `kubernetes` | Node label `burnin.glimmer.ai/verdict`, annotations `…/run-uid`, `…/at` | `--taint`: `…/unverified` taint on every node that has not Passed |
| `metal3` | the same label and annotations on a `BareMetalHost` (`--namespace`) | |

## Input

Files, directories (searched recursively for `*.json`, so a results directory
works as it is) and `-` for stdin. Only **terminal** deliveries count
(`RunPhaseChanged` with `Passed`, `Failed`, `Error`, `Cancelled`, `Skipped`);
checkpoints and per-test deliveries are ignored. Documents of another envelope
version are skipped with a warning, never guessed at; an envelope whose
`schemaVersion` major is newer than this build's is refused (skipped with a
warning when it was found by walking a directory). Per node, the most recently
*sent* envelope wins, and a `deliveryId` seen twice counts once, so file order
does not matter and redelivery is harmless.

## What a verdict means

The hard part of an integration is not the REST call, it is deciding when a node
may be promoted. The rules are the receiver rules in [sinks.md](sinks.md), made
code (`internal/integrate/decide.go`) and **fail-closed**:

| Outcome | When |
|---|---|
| `passed` | the run `Passed`, was **not** a baseline, every result covering the node `Passed`, and at least one gate was **applied** to it |
| `failed` | a result covering the node `Failed` with a `Measurement` violation (or with no violations listed, as older producers sent) |
| `inconclusive` | anything else: run `Error`/`Cancelled`/`Skipped`, a failure resting only on `Evidence` or `Authoring`, a node no result names, a `Passed` that applied no gate |
| `measured` | a baseline run — it gated nothing, so its `Passed` certifies nothing |

Only `passed` may promote. `inconclusive` is *unjudged*, not condemned: it is
recorded, never promoted, and never moves a status to failed. Statuses
(`--status-*`) move only on `passed` and `failed`.

The envelope carries node **names**, not serials. The name in the envelope must
equal the name in the target system (NetBox/Nautobot device name, MAAS hostname,
Ironic node name, Kubernetes node or BareMetalHost name). A node is written only
if **exactly one** object matches; no match or several is an error and nothing is
written for that node. See the name map below if the names differ, and the serial gate for lookups by serial.

## Safety

* **Dry run is the default.** Without `--apply`, lookups (`GET`) run so the plan
  names the real objects; every other call is printed as `would send`, not sent.
* **HTTPS only**, no redirects (so a credential cannot be replayed elsewhere), and
  no insecure-TLS switch; a private CA goes in `--ca-file`. MAAS listens on plain
  HTTP by default: put TLS in front of it.
* **Credentials never go in argv.** `--credential-file`, or
  `BURNIN_INTEGRATE_CREDENTIAL` (not both). They are not printed, and error text
  quotes only the response body.
* Writes are **idempotent**: a record that already holds this run's verdict is
  left alone (no second journal entry, no second patch).
* A failure on one node does not stop the others; the exit status is 3 if any
  node was not handled.

## Targets

Each call below was checked against the product's own API documentation.

**NetBox** — `GET /api/dcim/devices/?name=`, then `PATCH /api/dcim/devices/{id}/`
with `custom_fields` and, if asked, `status` (`offline`, `active`, `planned`,
`staged`, `failed`, `inventory`, `decommissioning`). `--journal` adds
`POST /api/extras/journal-entries/` (`assigned_object_type: dcim.device`, `kind`
`success`/`danger`/`warning`/`info`). Token v1 sends `Authorization: Token …`; a
v2 token (`nbt_…`) sends `Bearer`. The three custom fields must exist (type
text) and be assigned to the device's type; the API rejects unknown fields.

**Nautobot** — same endpoints; `Authorization: Token …`; a status is written as
`{"name": "Active"}`. `--journal` adds `POST /api/dcim/devices/{id}/notes/` with
`{"note": "…"}`.

**MAAS** — `GET /MAAS/api/2.0/machines/?hostname=`; tags are created with
`POST /tags/` if missing and moved with `POST /tags/{tag}/?op=update_nodes`
(`add`/`remove` a `system_id`); `--mark-broken` calls
`POST /machines/{system_id}/?op=mark_broken`. Authentication is OAuth 1.0
PLAINTEXT from the API key `consumer:token:secret`. Only tags with this adapter's
prefix are ever touched. MAAS has no "hold until Passed" state of its own; the tag
is the hold, for a tag-selected pool or a deployment policy to act on.

**Ironic** — `GET /v1/nodes/{name}`, `PATCH /v1/nodes/{uuid}` with a JSON Patch
adding `/extra/…`, and with `--maintenance` `PUT`/`DELETE
/v1/nodes/{uuid}/maintenance`. A hold is released on `passed` only when its reason
begins `burnin:`; a maintenance flag someone else set is never cleared. Header
`X-Auth-Token`; `--ironic-version` sets the microversion (default 1.46).

**Kubernetes** — `GET` then `PATCH /api/v1/nodes/{name}` with
`application/merge-patch+json`, carrying the `resourceVersion` just read so a
concurrent change is rejected instead of overwritten. A merge patch replaces
`spec.taints` as a whole, so other taints are sent back unchanged; only the
`burnin.glimmer.ai/unverified` taint is added or removed. Bearer token; it needs
`get` and `patch` on `nodes` and nothing else.

**Metal3** — the same label/annotation patch on
`/apis/metal3.io/v1alpha1/namespaces/{ns}/baremetalhosts/{name}`. Annotations are
informational; they do not drive Metal3 itself. Use them for a policy engine, or
the Ironic target against the Ironic Metal3 runs, to hold a host.

## Name map

`--name-map FILE` renames nodes before the lookup, one `NODE TARGET` pair per
line (`#` comments allowed):

```
gpu-01   gpu-01.dc1.example.com
```

Unlisted nodes keep their own name. A node listed twice, two nodes mapped to one
target, or a mapped target equal to another node's own name is an error.

## The serial gate

`burnin gate --store DIR --serial SERIAL` answers whether the hardware with a
serial is certified, with **no service of its own**: it reads the store written by
`burnin history ingest`. Exit 0 `pass`, 1 `fail`, 2 `unknown`, 3 error.

The envelope carries node names, not serials, and does not need to: the
fingerprint probe already records each serial as a digest
(`gpuSerialDigests`, `systemSerialDigest`, `boardSerialDigest`,
`nvmeSerialDigests`, `dimmSerialDigests`: SHA-256 of the trimmed serial, first 16
hex). The gate digests the serial you give it the same way and looks it up among
those metrics in the stored results, so the mapping is serial, to node, to the
node's latest verdict (the same fail-closed rules as above). No envelope field was
added, because the stored results already hold the mapping.

* The node's **newest sighting** is its current inventory, so a card moved to
  another node is attributed to where it was last seen.
* A serial in no ingested inventory, or in several nodes' current inventories, is
  `unknown`, never `pass`. So is a node whose latest verdict is `inconclusive` or
  `measured`. An empty or firmware-placeholder serial is an error.
* It works only on results from a probe that records serial digests, and on
  history that includes the probe's result.

## Not covered

* A long-running gate **service**. `burnin gate` is a command over a store; put it
  behind whatever your provisioning system can call (an exit-code hook).
* No receiver. Feed `burnin integrate` from the object-store or webhook sink's
  stored envelopes (any directory of them), or pipe a delivery to stdin.
* The `ConfigMap` and webhook sinks remain the delivery seam; nothing here
  changes the operator.
