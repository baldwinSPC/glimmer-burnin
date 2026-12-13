# Soaks

Long runs: segmenting, how metrics combine, and the capacity cost.

Part of the [design overview](README.md).

## Soaks

A soak holds load for hours or days. Two problems follow: the cost is fleet
capacity (a node is out of scheduling for the duration), and a long pod is likely
to be disrupted.

- `spec.soak.segmentSeconds` runs the test as a sequence of shorter pods, so an
  eviction, drain or reboot costs one segment, not the run. The verdict is still
  rendered once, over the clean segments.
- Each registered metric declares how it **combines** across segments (`Sum`,
  `Min`, `Max`, `Last` or `Attribution`) in `pkg/contract`, beside its name, because the
  distinction that bites is lifetime versus windowed: summing a lifetime ECC total
  across three windows would report four remapped rows as twelve.
- The capacity arithmetic is stated up front, and a run says what it expanded to.
  See [`soaks.md`](../soaks.md).
