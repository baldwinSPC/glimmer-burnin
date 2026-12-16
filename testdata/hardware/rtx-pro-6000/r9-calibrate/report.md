# First-contact calibration report, 2026-12-13

- Model: `amd:0x13c0`
- Nodes (1): node-b
- Runs: 5
- Calibrated from a `generated` profile
- Inputs digest: `sha256:561476d8bc74ddfa5295ea9aa8fe0ce31e323af402cd1edf2761613cb4376af1`
- Rule: `floor=p5-max(k*1.4826*MAD,margin*|median|); ceiling=p95+max(k*1.4826*MAD,margin*|median|); counters stay Equal 0` (k=3, margin=0.02)
- Fixtures: `cal-fixtures/` on the host (not committed: the sanitised run directories in `node-b/` hold the same raw files) (`MANIFEST.json` holds each file's SHA-256)

## Summary

10 gate(s) calibrated; 5 prediction(s) flagged.

## Predictions against measurements

| Test | Metric | Gate | Predicted | P5 | Median | P95 | Proposed | N | Flag |
|---|---|---|---|---|---|---|---|---|---|
| host-health-1 | xidEvents | == | 0 | 0 | 0 | 0 | 0 | 5 | kept |
| host-health-1 | thermalMarginC | >= | 5 | 43 | 43 | 58.2 | 42.14 | 5 | OFF |
| host-health-1 | pcieLinkWidthDeficit | == | 0 | 0 | 0 | 0 | 0 | 5 | kept |
| host-health-1 | powerLimitRatioPct | >= | 100 | 100 | 100 | 100 | 98 | 5 | ok |
| host-health-1 | amdgpuFatalEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | amdgpuPageFaultEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | elapsedS | - | - | 32 | 32 | 32.24 | - | 5 | UNGATED |
| host-health-1 | gpuTempC | - | - | 23.6 | 26 | 27.6 | - | 5 | UNGATED |
| host-health-1 | kernelFatalErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | kmsgAerUncorrectedEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | kmsgEdacUeEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | kmsgMceUncorrectedEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeCpuPackageTempC | - | - | 43.2 | 54 | 54.85 | - | 5 | UNGATED |
| host-health-1 | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeNicTempC | - | - | 39 | 40 | 40.8 | - | 5 | UNGATED |
| host-health-1 | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nodeNvmeTempC | - | - | 33.85 | 33.85 | 33.85 | - | 5 | UNGATED |
| host-health-1 | nvmeAvailableSparePct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| host-health-1 | nvmeCriticalWarning | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nvmeMediaErrorsDelta | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | nvmeTempC | - | - | 34 | 34 | 34 | - | 5 | UNGATED |
| host-health-1 | nvmeWearPct | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | pcieAerCorrectable | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | pcieAerFatal | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | pcieReplayErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| host-health-1 | powerDrawW | - | - | 48.436 | 96.69 | 96.85 | - | 5 | UNGATED |
| host-health-1 | xidFatalEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | sustainedClockSpreadPct | <= | 10 | 2.36 | 2.61 | 2.642 | 2.82 | 5 | OFF |
| clockprobe-2 | deviceCount | == | 4 | 4 | 4 | 4 | 4 | 5 | ok |
| clockprobe-2 | devicesUnjudged | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccCorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccCorrectedDram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccCorrectedSram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccUncorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccUncorrectedDram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | eccUncorrectedSram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | elapsedS | - | - | 75.08 | 75.09 | 75.402 | - | 5 | UNGATED |
| clockprobe-2 | enforcedPowerLimitW | - | - | 600 | 600 | 600 | - | 5 | UNGATED |
| clockprobe-2 | gpuTempC | - | - | 43 | 43 | 44.8 | - | 5 | UNGATED |
| clockprobe-2 | meanPowerW | - | - | 329.334 | 330.69 | 332.27 | - | 5 | UNGATED |
| clockprobe-2 | meanTempUnderLoadC | - | - | 39.42 | 40.1 | 41 | - | 5 | UNGATED |
| clockprobe-2 | memAppClockDefaultPct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| clockprobe-2 | memClockMHz | - | - | 12481 | 12481 | 12481 | - | 5 | UNGATED |
| clockprobe-2 | memClockPct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| clockprobe-2 | minSmClockPct | - | - | 93.21 | 93.21 | 93.21 | - | 5 | UNGATED |
| clockprobe-2 | nodeCpuPackageTempC | - | - | 39.975 | 40.75 | 42 | - | 5 | UNGATED |
| clockprobe-2 | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeNicTempC | - | - | 40.2 | 41 | 41 | - | 5 | UNGATED |
| clockprobe-2 | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | nodeNvmeTempC | - | - | 33.85 | 33.85 | 33.85 | - | 5 | UNGATED |
| clockprobe-2 | pcieLinkWidthDeficit | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | powerDrawW | - | - | 350.652 | 351.23 | 352.776 | - | 5 | UNGATED |
| clockprobe-2 | powerLimitRatioPct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| clockprobe-2 | smAppClockDefaultPct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| clockprobe-2 | smClockMHz | - | - | 2332.2 | 2333 | 2333.8 | - | 5 | UNGATED |
| clockprobe-2 | sustainedClockPct | - | - | 93.482 | 93.51 | 93.714 | - | 5 | UNGATED |
| clockprobe-2 | sustainedFmaThroughputTflops | - | - | 99.2552 | 99.271 | 99.3232 | - | 5 | UNGATED |
| clockprobe-2 | throttleEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | throttledSamples | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| clockprobe-2 | throughputConsistencyPct | - | - | 99.874 | 99.91 | 99.93 | - | 5 | UNGATED |
| clockprobe-2 | xidWindowsWatched | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | sustainedClockSpreadPct | <= | 10 | 1.702 | 1.76 | 1.85 | 2.117 | 5 | OFF |
| gpu-burn-3 | deviceCount | == | 4 | 4 | 4 | 4 | 4 | 5 | ok |
| gpu-burn-3 | boardLimitViolationS | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | deviceLost | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | devicesUnjudged | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | eccCorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | eccErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | eccUncorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | elapsedS | - | - | 600.02 | 600.02 | 600.03 | - | 5 | UNGATED |
| gpu-burn-3 | enforcedPowerLimitW | - | - | 600 | 600 | 600 | - | 5 | UNGATED |
| gpu-burn-3 | gpuTempC | - | - | 54 | 54 | 55.8 | - | 5 | UNGATED |
| gpu-burn-3 | iterationsCompleted | - | - | 21525.4 | 21538 | 21540.8 | - | 5 | UNGATED |
| gpu-burn-3 | meanPowerW | - | - | 599.47 | 599.72 | 599.814 | - | 5 | UNGATED |
| gpu-burn-3 | memClockMHz | - | - | 12481 | 12481 | 12481 | - | 5 | UNGATED |
| gpu-burn-3 | minPcieLinkGen | - | - | 5 | 5 | 5 | - | 5 | UNGATED |
| gpu-burn-3 | minPcieLinkWidth | - | - | 16 | 16 | 16 | - | 5 | UNGATED |
| gpu-burn-3 | minSmClockPct | - | - | 88.948 | 89.18 | 89.998 | - | 5 | UNGATED |
| gpu-burn-3 | minThermalMarginC | - | - | 19 | 21 | 21 | - | 5 | UNGATED |
| gpu-burn-3 | miscompares | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeCpuPackageTempC | - | - | 40.175 | 42.5 | 44.725 | - | 5 | UNGATED |
| gpu-burn-3 | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeNicTempC | - | - | 40.2 | 41 | 41 | - | 5 | UNGATED |
| gpu-burn-3 | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | nodeNvmeTempC | - | - | 33.85 | 33.85 | 33.85 | - | 5 | UNGATED |
| gpu-burn-3 | nonfiniteCount | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | pcieReplayErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | powerDrawW | - | - | 606.988 | 608.13 | 608.444 | - | 5 | UNGATED |
| gpu-burn-3 | powerLimitRatioPct | - | - | 100 | 100 | 100 | - | 5 | UNGATED |
| gpu-burn-3 | reliabilityViolationS | - | - | 2.1978 | 2.533 | 3.1496 | - | 5 | UNGATED |
| gpu-burn-3 | sdcDetections | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | smClockMHz | - | - | 2321 | 2322 | 2323.8 | - | 5 | UNGATED |
| gpu-burn-3 | soakMemoryCoveragePct | - | - | 1.05 | 1.05 | 1.05 | - | 5 | UNGATED |
| gpu-burn-3 | sustainedClockPct | - | - | 94.496 | 94.52 | 94.558 | - | 5 | UNGATED |
| gpu-burn-3 | sustainedThroughputTflops | - | - | 40.9292 | 40.936 | 40.9514 | - | 5 | UNGATED |
| gpu-burn-3 | thermalViolationS | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | throttleEvents | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | throttledSamples | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| gpu-burn-3 | xidWindowsWatched | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | hostToDeviceBandwidthGBs | >= | 32 | 42.876 | 43.05 | 43.154 | 42.01 | 5 | OFF |
| predicted-10de-2bb5-memory-bw | deviceToHostBandwidthGBs | >= | 32 | 46.374 | 47.78 | 47.984 | 45.26 | 5 | OFF |
| predicted-10de-2bb5-memory-bw | deviceToDeviceBandwidthGBs | - | - | 730.288 | 730.5 | 730.798 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccCorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccCorrectedDram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccCorrectedSram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccUncorrected | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccUncorrectedDram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | eccUncorrectedSram | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | elapsedS | - | - | 30.42 | 30.5 | 30.58 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | managedMemoryBandwidthGBs | - | - | 1432.14 | 1435.08 | 1436.51 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeCpuPackageTempC | - | - | 58.2 | 59 | 59.925 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeGpuEccCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeGpuEccUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeGpuRemapFailure | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeGpuRemapPending | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeMceCorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeMceUncorrectedErrors | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeNicTempC | - | - | 40 | 40 | 40.8 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeNvmeTempAlarm | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | nodeNvmeTempC | - | - | 33.85 | 33.85 | 33.85 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | pcieLinkWidthDeficit | - | - | 0 | 0 | 0 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | peerReadBandwidthGBs | - | - | 53.388 | 53.53 | 53.636 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | peerWriteBandwidthGBs | - | - | 53.356 | 53.52 | 53.632 | - | 5 | UNGATED |
| predicted-10de-2bb5-memory-bw | xidWindowsWatched | - | - | 0 | 0 | 0 | - | 5 | UNGATED |

WRONG: the predicted gate fails a healthy run. OFF: the proposal differs from the prediction by more than the tolerance (0.25). UNSTABLE: runs disagree on an exact gate. UNMEASURED: no run measured it, so the predicted value was kept. UNGATED: measured, but the profile has no gate for it.

## Catalog facts this run established

- `DefaultPowerW` = 600 (from `defaultPowerLimitW`)
- `GPUsPerNode` = 4 (from `deviceCount`)

Proposed as a diff, committed as `../calibration/rtx-pro-6000-catalog.diff`, and applied to `pkg/hwcatalog` by #1201.
