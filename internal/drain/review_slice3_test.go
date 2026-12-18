// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/drain/datadog"
	"github.com/dockwell/dockwell/internal/drain/syslog"
)

// H4: a token without its element and parameter names writes no structured
// data element, so a record never says `[ ="…"]`, which RFC 5424 refuses.
func TestSyslogTokenWithoutNamesWritesNoElement(t *testing.T) {
	for _, rec := range []syslog.Record{
		{Token: "fixture"},
		{Token: "fixture", TokenElement: "logtail@11993"},
		{Token: "fixture", TokenParam: "source_token"},
	} {
		out, _ := syslog.Append(nil, &rec, "line")
		if strings.Contains(string(out), "fixture") || strings.Contains(string(out), "[ ") {
			t.Fatalf("%q", out)
		}
	}
	// A whole token goes first, as its provider reads it.
	out, _ := syslog.Append(nil, &syslog.Record{Token: "fixture", TokenElement: "logtail@11993", TokenParam: "source_token"}, "line")
	if !strings.Contains(string(out), `[logtail@11993 source_token="fixture"][dockwell@32473`) {
		t.Fatalf("%q", out)
	}
}

// M1: a server's whole host group, at the bounds, fits an empty batch for
// Datadog, and the estimate is never below what's written, nor far above it.
func TestDatadogHostGroupFitsItsBatch(t *testing.T) {
	var f Folder
	var mono time.Duration
	start := time.Unix(1_800_000_000, 0)
	minute(t, &f, start, &mono, func(int) Sample {
		return Sample{Host: hostStats(time.Hour, MaxFilesystems, MaxDisks, MaxInterfaces, 100)}
	})
	m := minute(t, &f, start.Add(time.Minute), &mono, func(int) Sample {
		return Sample{Host: hostStats(time.Hour+time.Minute, MaxFilesystems, MaxDisks, MaxInterfaces, 200)}
	})
	if m == nil || len(m.Groups) != 1 {
		t.Fatal("no host minute")
	}
	g := m.Groups[0]
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	if !b.ResetMetrics(FormatDatadog) {
		t.Fatal("no room")
	}
	res := Host{Name: strings.Repeat("web-2.", 40), ID: "srv_01MA3CV2CW21H78M6Q8FWFAN1Z", Arch: "amd64", OS: "linux"}.Attributes(g.Resource)
	if !b.AppendGroup(m.At, res, g.Points, m.Points(0, 1)) {
		host, tags := splitHost(res)
		t.Fatalf("a %d-point host group refused: estimated %d bytes", len(g.Points), datadog.SeriesSize(host, tags, g.Points))
	}
	host, tags := splitHost(res)
	written, bound := len(b.raw), datadog.SeriesSize(host, tags, g.Points)
	if bound < written || bound > 2*written {
		t.Fatalf("wrote %d, estimated %d", written, bound)
	}
	// Escaping and cut tags stay within the estimate too.
	wide := [][2]string{{"service.name", strings.Repeat("\x01\"", 300)}, {"k", strings.Repeat("界", 300)}}
	out := datadog.AppendSeries(nil, 1, "\x02host", wide, g.Points[:3])
	if n := datadog.SeriesSize("\x02host", wide, g.Points[:3]); n < len(out) {
		t.Fatalf("wrote %d, estimated %d", len(out), n)
	}
}

// M2: repeated checks of a Datadog drain send one series, not a new one each
// time, as Datadog bills each name and tag set.
func TestDatadogChecksReuseOneSeries(t *testing.T) {
	var sets []string
	s := datadogSender(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v1/validate":
			_, _ = io.WriteString(w, `{"valid":true}`)
			return
		case "/api/v2/series":
			z, _ := gzip.NewReader(req.Body)
			var body struct {
				Series []struct {
					Metric string   `json:"metric"`
					Tags   []string `json:"tags"`
				} `json:"series"`
			}
			_ = json.NewDecoder(z).Decode(&body)
			for _, series := range body.Series {
				tags := slices.Clone(series.Tags)
				slices.Sort(tags)
				sets = append(sets, series.Metric+" "+strings.Join(tags, ","))
			}
		}
		w.WriteHeader(http.StatusAccepted)
	})
	for range 3 {
		if res := s.CheckSources(t.Context(), false, true); res.Sent != 1 {
			t.Fatal(res)
		}
	}
	slices.Sort(sets)
	if len(slices.Compact(sets)) != 2 {
		t.Fatalf("checks made %d series: %v", len(slices.Compact(sets)), sets)
	}
}

// L1: a receipt cut at 16 KiB just after a comma counts the entries it
// holds, not one more.
func TestDatadogErrorsCutAfterAComma(t *testing.T) {
	body := `{"errors":[` + strings.Repeat(`"e",`, 3)
	if got := datadog.Errors([]byte(body), 100); got != 3 {
		t.Fatalf("%d, want 3", got)
	}
	// At the 16 KiB a receipt is read to, cut just after a comma.
	full := `{"errors":[` + strings.Repeat(`"error",`, 4000)
	entries := (responseBytes - len(`{"errors":[`)) / len(`"error",`)
	if got := datadog.Errors([]byte(full[:len(`{"errors":[`)+entries*len(`"error",`)]), 10000); got != entries {
		t.Fatalf("%d at the cut, want %d", got, entries)
	}
}
