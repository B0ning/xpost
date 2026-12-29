package logging

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"xpost/internal/trace"
)

func BenchmarkObservability(b *testing.B) {
	b.Setenv(LevelEnv, "info")
	b.Setenv(FormatEnv, "json")
	previous := Default()
	b.Cleanup(func() { SetDefault(previous); slog.SetDefault(previous); trace.SetSink(nil) })
	store := trace.NewStore(4, 128)
	ctx := WithRequestID(store.ToContext(b.Context(), store.Start()), "834d8d39cdda7138364e0e6730eb7f6e")
	event := Event{Name: "http_request", Stage: "parse_full", Outcome: "failed", ErrorCode: "TWEET_FAILED", Duration: 120 * time.Millisecond}
	for _, name := range []string{"discard", "file", "slow_writer", "failed_writer"} {
		b.Run(name, func(b *testing.B) {
			var sink io.Writer = io.Discard
			switch name {
			case "file":
				file, err := os.OpenFile(filepath.Join(b.TempDir(), "sink"), os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = file.Close() })
				sink = file
			case "slow_writer":
				sink = writeFunc(func(p []byte) (int, error) { time.Sleep(time.Millisecond); return len(p), nil })
			case "failed_writer":
				sink = writeFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
			}
			Init(sink)
			before := WriteFailures()
			b.ReportAllocs()
			for b.Loop() {
				trace.Log(ctx, "upstream-request", "mirror=%s status=%d", "fx", 502)
				Emit(ctx, slog.LevelWarn, "http request", event, slog.String("path", "/api/tweet"), slog.Int("status", 502))
			}
			b.ReportMetric(float64(WriteFailures()-before)/float64(b.N), "lost/op")
		})
	}
}
