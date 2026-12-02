package accesslog

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/traefik/traefik/v3/pkg/middlewares/capture"
	"github.com/traefik/traefik/v3/pkg/middlewares/observability"
	"github.com/traefik/traefik/v3/pkg/observability/logs"
	"github.com/traefik/traefik/v3/pkg/observability/metrics"
	otypes "github.com/traefik/traefik/v3/pkg/observability/types"
)

type outputFunc func([]byte) (int, error)

func (f outputFunc) Write(p []byte) (int, error) { return f(p) }

func TestAuditOutput(t *testing.T) {
	row := []byte("{}\n")
	for _, tc := range []struct {
		name   string
		data   []byte
		n      int
		err    error
		result writeResult
	}{
		{"complete", row, 3, nil, completeWrite},
		{"short", row, 2, nil, unconfirmedWrite},
		{"error after full write", row, 3, io.ErrClosedPipe, unconfirmedWrite},
		{"error after short write", row, 1, io.ErrShortWrite, unconfirmedWrite},
		{"empty write", nil, 0, nil, unconfirmedWrite},
		{"unterminated row", row[:2], 2, nil, unconfirmedWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			sink := &auditOutput{out: outputFunc(func(p []byte) (int, error) {
				calls++
				assert.Equal(t, tc.data, p)
				return tc.n, tc.err
			})}
			n, err := sink.Write(tc.data)
			assert.Equal(t, tc.n, n)
			assert.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.result, sink.result)
			_, _ = sink.Write(tc.data)
			assert.Equal(t, unconfirmedWrite, sink.result)
			assert.Equal(t, 2, calls)
		})
	}
}

func TestPublicAuditIsOptIn(t *testing.T) {
	for _, cfg := range []*otypes.AccessLog{
		{Format: JSONFormat},
		{Format: CommonFormat, PublicStdoutWriteMetrics: true},
		{Format: JSONFormat, FilePath: t.TempDir() + "/access.log", PublicStdoutWriteMetrics: true},
	} {
		h, err := NewHandler(t.Context(), cfg)
		require.NoError(t, err)
		assert.Nil(t, h.auditOutput)
		assert.Equal(t, h.file, h.logger.Out)
		if cfg.Format == JSONFormat {
			assert.Equal(t, &logrus.JSONFormatter{}, h.logger.Formatter)
		}
		require.NoError(t, h.Close())
	}
}

func TestPublicAuditStdoutRows(t *testing.T) {
	metrics.RegisterPrometheus(t.Context(), &otypes.Prometheus{})
	parse := func() map[string]int {
		t.Helper()
		w := httptest.NewRecorder()
		metrics.PrometheusHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, w.Code)
		out := map[string]int{}
		for line := range strings.SplitSeq(w.Body.String(), "\n") {
			name, value, _ := strings.Cut(line, " ")
			if labels, ok := strings.CutPrefix(name, "traefik_accesslog_stdout_rows_total"); ok {
				n, err := strconv.Atoi(value)
				require.NoError(t, err)
				out[labels] = n
			}
		}
		require.Len(t, out, 4)
		return out
	}

	for _, tc := range []struct {
		name, entrypoint, outcome       string
		abort, filter, badFormat, short bool
	}{
		{name: "complete", entrypoint: "web", outcome: "written"},
		{name: "aborted response", entrypoint: "websecure", outcome: "written", abort: true},
		{name: "private entrypoint", entrypoint: "private-arbitrary"},
		{name: "filtered", entrypoint: "web", filter: true},
		{name: "JSON formatter error", entrypoint: "websecure", outcome: "unconfirmed", badFormat: true},
		{name: "short stdout write", entrypoint: "web", outcome: "unconfirmed", short: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &otypes.AccessLog{Format: JSONFormat, PublicStdoutWriteMetrics: true}
			if tc.filter {
				cfg.Filters = &otypes.AccessLogFilters{StatusCodes: []string{"500-599"}}
			}
			h, err := NewHandler(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, h.Close()) })
			var data bytes.Buffer
			h.auditOutput.out = &data
			if tc.short {
				h.auditOutput.out = outputFunc(func(p []byte) (int, error) { return data.Write(p[:len(p)-1]) })
			}
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.badFormat {
					GetLogData(r).Core["synthetic"] = make(chan int)
				}
				w.WriteHeader(http.StatusOK)
				if tc.abort {
					panic(http.ErrAbortHandler)
				}
			})
			logger, err := h.AliceConstructor()(NewFieldHandler(target, logs.EntryPointName, tc.entrypoint, nil))
			require.NoError(t, err)
			captured, err := capture.Wrap(logger)
			require.NoError(t, err)
			handler := observability.WithObservabilityHandler(captured, observability.Observability{AccessLogsEnabled: true})
			before := parse()
			serve := func() {
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/synthetic", nil))
			}
			// A second row uses the same writer and must start with a fresh outcome.
			for range 2 {
				if tc.abort {
					require.PanicsWithValue(t, http.ErrAbortHandler, serve)
				} else {
					serve()
				}
			}
			after := parse()
			for labels, n := range before {
				if tc.outcome != "" && labels == `{entrypoint="`+tc.entrypoint+`",outcome="`+tc.outcome+`"}` {
					n += 2
				}
				assert.Equal(t, n, after[labels], labels)
			}
			switch {
			case tc.badFormat || tc.filter:
				assert.Empty(t, data.Bytes())
			case tc.short:
				assert.NotEqual(t, byte('\n'), data.Bytes()[data.Len()-1])
			default:
				decoder := json.NewDecoder(&data)
				var firstOrdinal int
				for i := range 2 {
					var entry struct {
						EntryPoint string `json:"entryPointName"`
						Ordinal    int    `json:"RequestCount"`
					}
					require.NoError(t, decoder.Decode(&entry))
					assert.Equal(t, tc.entrypoint, entry.EntryPoint)
					assert.Positive(t, entry.Ordinal)
					if i == 0 {
						firstOrdinal = entry.Ordinal
					} else {
						assert.Greater(t, entry.Ordinal, firstOrdinal)
					}
				}
				assert.ErrorIs(t, decoder.Decode(new(any)), io.EOF)
			}
		})
	}
}
