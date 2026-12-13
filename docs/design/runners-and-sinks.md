# The runner contract and sinks

The interface to a runner image, and the only way a verdict leaves the operator.

Part of the [design overview](README.md).

## The runner contract

A runner is any container image that:

- exits **0 pass, 1 fail, 2 skip**, and **anything else is an `Error`**;
- prints `key=value` metrics on stdout (last occurrence wins, so it may report
  progressively), with lowerCamelCase names whose unit suffix is registered in
  [`pkg/contract`](../../pkg/contract/metrics.go);
- declares a skip with an upper-case `*_SKIP` marker line, because an unrecovered
  Go panic also exits 2 and must not read as "not applicable";
- reads its inputs from `BURNIN_*` environment variables (duration, Pair role and
  peer, Group rank and root, and so on).

**Exit 1 is the expensive code.** It condemns a node permanently and is never
retried, so a runner uses it only for a measured shortfall, and reports "no
usable device", "wrong architecture" or any internal fault as an error. This is
the vendor seam: the contract is the whole interface, in any language.
[`runner-contract.md`](../runner-contract.md) is the specification.

Runner images ship no vendor redistributables; drivers are injected from the host.
Default images are pinned per kind in
[`pkg/runnerimages/images.go`](../../pkg/runnerimages/images.go), each pin a claim
that this exact build ran on hardware, which is why a tag is never re-published
and a pin moves only after verification. Images are signed
([`verifying-images.md`](../verifying-images.md)).

## Sinks

A `BurnInSink` is the only way a verdict leaves the operator. A **versioned
delivery envelope** carries the run, every result, each violated threshold
classified by cause, the unmeasurable and not-evaluated gates, and a `baseline`
flag. Delivery is at-least-once with a stable `deliveryId`, so a receiver
deduplicates; fields are added and never repurposed, so an older consumer decodes
a newer envelope. `Webhook`, `ConfigMap`, `Prometheus`, `S3` and `OTLP` are the five sinks.
The detail, including the things consumers get wrong, is in
[`sinks.md`](../sinks.md).
