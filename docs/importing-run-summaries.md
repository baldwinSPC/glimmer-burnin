# Importing run summaries

If another system reads this project's results, the contract is the **run
summary envelope**, `schemaVersion` `v1`. It is described in
[sinks.md](sinks.md#the-envelope-field-by-field).

## Validate against the JSON Schema

The schema is published at a stable path:

[`pkg/contract/schema/envelope.schema.json`](../pkg/contract/schema/envelope.schema.json)

Pin it to a release tag, for example:

```
https://raw.githubusercontent.com/baldwinSPC/glimmer-burnin/<tag>/pkg/contract/schema/envelope.schema.json
```

Validate each envelope you receive against it, in whatever language you use.

## Do not import the Go packages

Do not import `pkg/contract` or other Go packages from this repository to read
envelopes. They are internal to this project and may move or change without
notice. The schema is the contract, and it is the only thing kept stable for
importers.

## What stays stable

- The schema is generated from the Go types. `go test ./hack/envelopeschema`
  fails if the committed schema and the types differ, so the schema cannot drift
  from what is sent.
- Within `v1`, fields are only added. The schema does not forbid unknown
  fields, so ignore any field you do not recognise.
- Refuse an envelope whose `schemaVersion` major is newer than the one you
  support. Treat a missing `schemaVersion` as `v1`.

The full rules are in
[sinks.md](sinks.md#versioning-add-fields-never-repurpose-them).
