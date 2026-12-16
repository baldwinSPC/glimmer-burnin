# First-contact calibration report, 2026-12-16

- Model: `nvidia:0x2bb5`
- Nodes (1): node-b
- Runs: 5
- Calibrated from a `generated` profile
- Inputs digest: `sha256:c9a3665ace165d289160645cf2be425e2eea5c2713951bc3fe2f096fd9e6a4cf`
- Rule: `floor=p5-max(k*1.4826*MAD,margin*|median|); ceiling=p95+max(k*1.4826*MAD,margin*|median|); counters stay Equal 0` (k=3, margin=0.02)
- Fixtures: `(not committed; the sanitised run directories beside this report are the inputs)` (`MANIFEST.json` holds each file's SHA-256)

## Summary

6 gate(s) calibrated; 2 prediction(s) flagged.

## Predictions against measurements

| Test | Metric | Gate | Predicted | P5 | Median | P95 | Proposed | N | Flag |
|---|---|---|---|---|---|---|---|---|---|
| nccl-node-pcie-p2p | busBandwidthGBs | >= | 30 | 40.744 | 40.81 | 40.834 | 39.92 | 5 | OFF |
| nccl-node-pcie-p2p | miscompares | == | 0 | 0 | 0 | 0 | 0 | 5 | kept |
| nccl-node-pcie-p2p | ncclTransportMatches | == | 1 | 1 | 1 | 1 | 1 | 5 | ok |
| nccl-node-pcie-p2p | algBandwidthGBs | - | - | 27.16 | 27.2 | 27.218 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthAt1MiBGBs | - | - | 25.094 | 25.19 | 25.34 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthAt256MiBGBs | - | - | 40.744 | 40.81 | 40.834 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthAt64MiBGBs | - | - | 40.264 | 40.28 | 40.29 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthAt8BGBs | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthAt8MiBGBs | - | - | 38.662 | 38.69 | 38.756 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthKneeBytes | - | - | 1.04858e+06 | 1.04858e+06 | 1.04858e+06 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | busBandwidthPlateauGBs | - | - | 39.912 | 39.93 | 39.954 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyAt1MiBUs | - | - | 62.072 | 62.45 | 62.674 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyAt256MiBUs | - | - | 9861.42 | 9867.68 | 9882.96 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyAt64MiBUs | - | - | 2498.34 | 2499.04 | 2499.99 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyAt8BUs | - | - | 10.99 | 11.09 | 16.146 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyAt8MiBUs | - | - | 324.668 | 325.2 | 325.45 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | latencyUs | - | - | 10.99 | 11.09 | 16.146 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeCpuPackageTempC | - | - | 42.825 | 50.375 | 51.5 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeNicTempC | - | - | 38 | 38 | 39 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-p2p | nodeNvmeTempC | - | - | 30.85 | 30.85 | 30.85 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthGBs | >= | 3 | 5.23 | 5.23 | 5.246 | 5.125 | 5 | OFF |
| nccl-node-pcie-shm | miscompares | == | 0 | 0 | 0 | 0 | 0 | 5 | kept |
| nccl-node-pcie-shm | ncclTransportMatches | == | 1 | 1 | 1 | 1 | 1 | 5 | ok |
| nccl-node-pcie-shm | algBandwidthGBs | - | - | 3.49 | 3.49 | 3.498 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthAt1MiBGBs | - | - | 4.918 | 4.96 | 5.004 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthAt256MiBGBs | - | - | 5.22 | 5.23 | 5.23 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthAt64MiBGBs | - | - | 5.204 | 5.23 | 5.238 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthAt8BGBs | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthAt8MiBGBs | - | - | 5.23 | 5.23 | 5.246 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthKneeBytes | - | - | 1.04858e+06 | 1.04858e+06 | 1.04858e+06 | - | 5 | UNGATED |
| nccl-node-pcie-shm | busBandwidthPlateauGBs | - | - | 5.15 | 5.16 | 5.178 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyAt1MiBUs | - | - | 314.524 | 316.81 | 319.644 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyAt256MiBUs | - | - | 77030.3 | 77059.2 | 77124.2 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyAt64MiBUs | - | - | 19215.9 | 19235.2 | 19345.2 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyAt8BUs | - | - | 12.578 | 12.73 | 13.208 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyAt8MiBUs | - | - | 2398.35 | 2404.02 | 2404.77 | - | 5 | UNGATED |
| nccl-node-pcie-shm | latencyUs | - | - | 12.578 | 12.73 | 13.208 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeCpuPackageTempC | - | - | 53.4 | 53.625 | 54.45 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeNicTempC | - | - | 38 | 38 | 39 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| nccl-node-pcie-shm | nodeNvmeTempC | - | - | 30.85 | 30.85 | 30.85 | - | 5 | UNGATED |

WRONG: the predicted gate fails a healthy run. OFF: the proposal differs from the prediction by more than the tolerance (0.25). UNSTABLE: runs disagree on an exact gate. UNMEASURED: no run measured it, so the predicted value was kept. UNGATED: measured, but the profile has no gate for it.
