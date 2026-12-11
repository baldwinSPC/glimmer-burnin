package htmlreport

import "github.com/baldwinSPC/glimmer-burnin/pkg/report"

// addTimeSections fills the sections that need the whole Input rather than the
// verdict of record. Both formats call it, so they cannot disagree about what
// happened over time.
func addTimeSections(p *page, in report.Input) {
	if in.FromStatus {
		p.StatusBanner = report.StatusBanner
	}
	p.History = buildHistory(in)
	p.Charts = buildCharts(in)
	p.Faults = buildFaults(in)
	p.Devices = buildDevices(report.BuildView(in), in.Artifacts)
}
