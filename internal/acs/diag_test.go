package acs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prawirdani/opticore/internal/cwmp"
)

func TestTransferArgsValidation(t *testing.T) {
	bad := []struct {
		name, args, want string
	}{
		{"download_test", `{}`, "url is required"},
		{"download_test", `{"url":"http://a b/x"}`, "whitespace"},
		{"download_test", `{"url":"https://h/x"}`, "scheme"},
		{"download_test", `{"url":"tftp://h/x"}`, "scheme"},
		{"download_test", `{"url":"/relative"}`, "absolute"},
		{"download_test", `{"url":"http://h/x","dscp":64}`, "dscp"},
		{"download_test", `{"url":"http://h/x","dscp":-1}`, "dscp"},
		{"download_test", `{"url":"http://h/x","ethernet_priority":8}`, "ethernet_priority"},
		{"download_test", `{"url":"http://h/x","connections":9}`, "connections"},
		{"download_test", `{"url":"http://h/x","connections":-1}`, "connections"},
		{"download_test", `[1]`, "args must be"},
		{"upload_test", `{"url":"http://h/x"}`, "file_length"},
		{"upload_test", `{"url":"http://h/x","file_length":1073741825}`, "file_length"},
		{"upload_test", `{"file_length":10}`, "url is required"},
		{"upload_test", `{"url":"https://h/x","file_length":10}`, "scheme"},
	}
	for _, tc := range bad {
		var err error
		if tc.name == "download_test" {
			_, err = parseDownloadArgs(json.RawMessage(tc.args))
		} else {
			_, err = parseUploadArgs(json.RawMessage(tc.args))
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: err = %v, want %q", tc.name, tc.args, err, tc.want)
		}
	}
	good := []string{
		`{"url":"http://10.0.0.1/100MB.bin"}`,
		`{"url":"FTP://h/f","dscp":63,"ethernet_priority":7,"connections":8,"interface":"wan"}`,
		`{"url":"http://h/x","dscp":0,"ethernet_priority":0,"connections":0}`,
	}
	for _, g := range good {
		if _, err := parseDownloadArgs(json.RawMessage(g)); err != nil {
			t.Errorf("download %s: %v", g, err)
		}
	}
	for _, n := range []string{"1", "1073741824"} {
		if _, err := parseUploadArgs(json.RawMessage(`{"url":"http://h/u","file_length":` + n + `}`)); err != nil {
			t.Errorf("upload file_length %s: %v", n, err)
		}
	}
}

func TestTransferObject(t *testing.T) {
	cases := []struct{ root, name, want string }{
		{"InternetGatewayDevice.", "download_test", "InternetGatewayDevice.DownloadDiagnostics."},
		{"InternetGatewayDevice.", "upload_test", "InternetGatewayDevice.UploadDiagnostics."},
		{"Device.", "download_test", "Device.IP.Diagnostics.DownloadDiagnostics."},
		{"Device.", "upload_test", "Device.IP.Diagnostics.UploadDiagnostics."},
	}
	for _, tc := range cases {
		if got, err := transferObject(tc.root, tc.name); err != nil || got != tc.want {
			t.Errorf("transferObject(%q, %q) = %q, %v; want %q", tc.root, tc.name, got, err, tc.want)
		}
	}
	if _, err := transferObject("", "download_test"); err == nil || !strings.Contains(err.Error(), "DownloadDiagnostics") {
		t.Errorf("unknown root err = %v", err)
	}
}

func TestTransferSetWritesOnlyGivenLeaves(t *testing.T) {
	obj := "InternetGatewayDevice.DownloadDiagnostics."
	names := func(v []cwmp.ParamValue) map[string]string {
		m := map[string]string{}
		for _, p := range v {
			m[strings.TrimPrefix(p.Name, obj)] = p.Value
		}
		return m
	}
	got := names(transferSet(obj, "DownloadURL", "http://h/x", 0, "", nil, nil, 0, true))
	if len(got) != 2 || got["DiagnosticsState"] != "Requested" || got["DownloadURL"] != "http://h/x" {
		t.Errorf("minimal SPV = %v", got)
	}
	zero, five := 0, 5
	got = names(transferSet(obj, "UploadURL", "ftp://h/u", 1000, "wan", &zero, &five, 4, true))
	want := map[string]string{"DiagnosticsState": "Requested", "UploadURL": "ftp://h/u", "TestFileLength": "1000",
		"Interface": "wan", "DSCP": "0", "EthernetPriority": "5", "NumberOfConnections": "4"}
	if len(got) != len(want) {
		t.Errorf("full SPV = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("SPV %s = %q, want %q", k, got[k], v)
		}
	}
	// A device without NumberOfConnections never gets it.
	if got := names(transferSet(obj, "DownloadURL", "http://h/x", 0, "", nil, nil, 4, false)); len(got) != 2 {
		t.Errorf("SPV without NumberOfConnections leaf = %v", got)
	}
}

func TestParseDiagTime(t *testing.T) {
	want := time.Date(2026, 12, 2, 10, 0, 1, 500000000, time.UTC)
	for _, s := range []string{
		"2026-12-02T10:00:01.5Z",
		"2026-12-02T10:00:01.500Z",
		"2026-12-02T10:00:01.500000Z",
		"2026-12-02T10:00:01.500000000Z",
		"2026-12-02T17:00:01.500000+07:00",
		"2026-12-02T10:00:01.500000",
		" 2026-12-02T10:00:01.5Z ",
	} {
		got, ok := parseDiagTime(s)
		if !ok || !got.Equal(want) {
			t.Errorf("parseDiagTime(%q) = %v, %v; want %v", s, got, ok, want)
		}
	}
	for _, s := range []string{"", "yesterday", "2026-12-02"} {
		if _, ok := parseDiagTime(s); ok {
			t.Errorf("parseDiagTime(%q) parsed", s)
		}
	}
}

func TestThroughputAndDuration(t *testing.T) {
	if got := throughput(104857600, 8392*time.Millisecond); got != 99959581 {
		t.Errorf("throughput = %d, want 99959581", got)
	}
	if got := throughput(1000, 0); got != 0 {
		t.Errorf("zero duration throughput = %d", got)
	}
	if got := throughput(1000, -time.Second); got != 0 {
		t.Errorf("negative duration throughput = %d", got)
	}
	if d := transferDuration("2026-12-02T10:00:05Z", "2026-12-02T10:00:01Z"); d != 0 {
		t.Errorf("EOM before BOM = %v, want 0", d)
	}
	if d := transferDuration("0001-01-01T00:00:00Z", "0001-01-01T00:00:00Z"); d != 0 {
		t.Errorf("unset times = %v, want 0", d)
	}
	if d := transferDuration("", "2026-12-02T10:00:01Z"); d != 0 {
		t.Errorf("missing BOM = %v, want 0", d)
	}
}

func pv(obj string, kv ...string) []cwmp.ParamValue {
	var out []cwmp.ParamValue
	for i := 0; i < len(kv); i += 2 {
		out = append(out, cwmp.ParamValue{Name: obj + kv[i], Value: kv[i+1]})
	}
	return out
}

func TestTransferResult(t *testing.T) {
	dl := "InternetGatewayDevice.DownloadDiagnostics."
	state, ok, res, err := diagResult("InternetGatewayDevice.", "download_test", pv(dl,
		"DiagnosticsState", "Completed",
		"ROMTime", "2026-12-02T10:00:00.000100Z",
		"BOMTime", "2026-12-02T10:00:00.100000Z",
		"EOMTime", "2026-12-02T10:00:08.492000Z",
		"TCPOpenRequestTime", "2026-12-02T10:00:00.000200Z",
		"TCPOpenResponseTime", "2026-12-02T10:00:00.000300Z",
		"TestBytesReceived", "104857600",
		"TotalBytesReceived", "105000000",
		"IPAddressUsed", "10.0.0.2",
		"X_HW_Vendor", "v",
		"PerConnectionResult.1.TestBytesReceived", "1",
	))
	if err != nil || !ok || state != "Completed" {
		t.Fatalf("diagResult = %q %v %v", state, ok, err)
	}
	b, _ := json.Marshal(res)
	var got struct {
		State      string            `json:"state"`
		BOM        string            `json:"bom_time"`
		Bytes      int64             `json:"bytes"`
		Total      *int64            `json:"total_bytes"`
		DurationMS int64             `json:"duration_ms"`
		BPS        int64             `json:"throughput_bps"`
		IP         string            `json:"ip_address_used"`
		Raw        map[string]string `json:"raw"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Bytes != 104857600 || got.Total == nil || *got.Total != 105000000 ||
		got.DurationMS != 8392 || got.BPS != 99959581 || got.IP != "10.0.0.2" ||
		got.BOM != "2026-12-02T10:00:00.100000Z" {
		t.Errorf("result = %s", b)
	}
	if got.Raw["X_HW_Vendor"] != "v" || got.Raw["PerConnectionResult.1.TestBytesReceived"] != "1" || len(got.Raw) != 11 {
		t.Errorf("raw = %v", got.Raw)
	}

	// Upload counts TestFileLength and TotalBytesSent; a missing total is omitted.
	ul := "Device.IP.Diagnostics.UploadDiagnostics."
	_, ok, res, _ = diagResult("Device.", "upload_test", pv(ul,
		"DiagnosticsState", "Completed",
		"BOMTime", "2026-12-02T10:00:00Z",
		"EOMTime", "2026-12-02T10:00:02Z",
		"TestFileLength", "1000",
		"TotalBytesReceived", "999", // a download-only leaf must not count
	))
	if !ok || res["bytes"] != int64(1000) || res["throughput_bps"] != int64(4000) || res["duration_ms"] != int64(2000) {
		t.Errorf("upload result = %v", res)
	}
	if _, has := res["total_bytes"]; has {
		t.Errorf("total_bytes present without TotalBytesSent: %v", res)
	}
	_, _, res, _ = diagResult("Device.", "upload_test", pv(ul, "DiagnosticsState", "Completed", "TotalBytesSent", "1200"))
	if res["total_bytes"] != int64(1200) || res["throughput_bps"] != int64(0) {
		t.Errorf("upload total/zero-duration = %v", res)
	}

	// Every state other than Completed is a failure, wording kept.
	for _, s := range []string{"Error_InitConnectionFailed", "Error_NoResponse", "Error_TransferFailed",
		"Error_PasswordRequestFailed", "Error_LoginFailed", "Error_NoTransferMode", "Error_NoPASV",
		"Error_IncorrectSize", "Error_Timeout", "X_HW_Error_Busy", "Complete", ""} {
		state, ok, _, _ := diagResult("InternetGatewayDevice.", "download_test", pv(dl, "DiagnosticsState", s))
		if ok || state != s {
			t.Errorf("state %q: ok = %v, state = %q", s, ok, state)
		}
	}
	// Ping keeps its own success word.
	if _, ok, _, _ := diagResult("InternetGatewayDevice.", "ping",
		pv("InternetGatewayDevice.IPPingDiagnostics.", "DiagnosticsState", "Complete")); !ok {
		t.Error("ping Complete not ok")
	}
	if _, _, _, err := diagResult("", "upload_test", nil); err == nil {
		t.Error("unknown root accepted")
	}
}

func TestDiagRead(t *testing.T) {
	if n, _ := diagRead("InternetGatewayDevice.", "download_test"); len(n) != 1 || n[0] != "InternetGatewayDevice.DownloadDiagnostics." {
		t.Errorf("download read = %v", n)
	}
	if n, _ := diagRead("Device.", "upload_test"); len(n) != 1 || n[0] != "Device.IP.Diagnostics.UploadDiagnostics." {
		t.Errorf("upload read = %v", n)
	}
	if n, _ := diagRead("InternetGatewayDevice.", "ping"); len(n) != 6 {
		t.Errorf("ping read = %v", n)
	}
}
