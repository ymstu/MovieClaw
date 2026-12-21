package httpapi

import "testing"

func BenchmarkM2JobsList(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/jobs?limit=50", cookies)
}

func BenchmarkM2JobsHealth(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/jobs/health", cookies)
}

func BenchmarkM2ScheduledTasks(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/scheduled-tasks", cookies)
}

func BenchmarkM2ScrapeConfig(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/scrape/config", cookies)
}
