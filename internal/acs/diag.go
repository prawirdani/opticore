package acs

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prawirdani/opticore/internal/cwmp"
)

// A CPE runs one diagnostic at a time and reports every one of them with the
// same 8 DIAGNOSTICS COMPLETE, so ping and the TR-143 transfer tests share one
// waiting slot per device.
func isDiag(name string) bool {
	return name == "ping" || name == "download_test" || name == "upload_test"
}

// DownloadArgs is the args of a download_test task (TR-143 DownloadDiagnostics).
// Only URL is required. DSCP and EthernetPriority are pointers so an explicit 0
// is written while an omitted one leaves the device's value alone.
type DownloadArgs struct {
	URL              string `json:"url"`
	Interface        string `json:"interface,omitempty"`
	DSCP             *int   `json:"dscp,omitempty"`
	EthernetPriority *int   `json:"ethernet_priority,omitempty"`
	Connections      int    `json:"connections,omitempty"`
}

// UploadArgs is the args of an upload_test task (TR-143 UploadDiagnostics).
// URL and FileLength are required.
type UploadArgs struct {
	URL              string `json:"url"`
	FileLength       int64  `json:"file_length"`
	Interface        string `json:"interface,omitempty"`
	DSCP             *int   `json:"dscp,omitempty"`
	EthernetPriority *int   `json:"ethernet_priority,omitempty"`
	Connections      int    `json:"connections,omitempty"`
}

const (
	transferMaxConnections = 8
	uploadMaxFileLength    = 1 << 30
)

func parseDownloadArgs(raw json.RawMessage) (DownloadArgs, error) {
	var a DownloadArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return a, errors.New(`args must be {"url": "http://host/path", "interface": "", "dscp": 0, "ethernet_priority": 0, "connections": 0}`)
		}
	}
	return a, checkTransfer(a.URL, a.DSCP, a.EthernetPriority, a.Connections)
}

func parseUploadArgs(raw json.RawMessage) (UploadArgs, error) {
	var a UploadArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return a, errors.New(`args must be {"url": "http://host/path", "file_length": 10485760, "interface": "", "dscp": 0, "ethernet_priority": 0, "connections": 0}`)
		}
	}
	if err := checkTransfer(a.URL, a.DSCP, a.EthernetPriority, a.Connections); err != nil {
		return a, err
	}
	if a.FileLength < 1 || a.FileLength > uploadMaxFileLength {
		return a, fmt.Errorf("file_length must be between 1 and %d bytes", uploadMaxFileLength)
	}
	return a, nil
}

// checkTransfer validates what download_test and upload_test share. TR-143
// transfers are HTTP or FTP; HTTPS is not part of it.
func checkTransfer(raw string, dscp, prio *int, conns int) error {
	if raw == "" {
		return errors.New("url is required")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("url must not contain whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("url must be an absolute http:// or ftp:// URL")
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "ftp" {
		return fmt.Errorf("url scheme %q is not supported; TR-143 allows http and ftp", u.Scheme)
	}
	if dscp != nil && (*dscp < 0 || *dscp > 63) {
		return errors.New("dscp must be between 0 and 63")
	}
	if prio != nil && (*prio < 0 || *prio > 7) {
		return errors.New("ethernet_priority must be between 0 and 7")
	}
	if conns < 0 || conns > transferMaxConnections {
		return fmt.Errorf("connections must be 0 (device default) or between 1 and %d", transferMaxConnections)
	}
	return nil
}

// transferObject maps the device root to the TR-143 diagnostics object of a
// download_test or upload_test.
func transferObject(root, name string) (string, error) {
	obj := "DownloadDiagnostics."
	if name == "upload_test" {
		obj = "UploadDiagnostics."
	}
	switch root {
	case "InternetGatewayDevice.":
		return root + obj, nil
	case "Device.":
		return "Device.IP.Diagnostics." + obj, nil
	}
	return "", fmt.Errorf("device root %q is unknown; cannot locate %s", root, strings.TrimSuffix(obj, "."))
}

// transferSet starts a transfer test. Only the leaves the caller gave are
// written: vendors differ, and one unknown leaf faults the whole SPV.
// NumberOfConnections is written only when the device reports it (hasConns).
func transferSet(obj, urlLeaf, rawURL string, fileLength int64, iface string, dscp, prio *int, conns int, hasConns bool) []cwmp.ParamValue {
	vals := []cwmp.ParamValue{
		{Name: obj + "DiagnosticsState", Value: "Requested", Type: "xsd:string"},
		{Name: obj + urlLeaf, Value: rawURL, Type: "xsd:string"},
	}
	if fileLength > 0 {
		vals = append(vals, cwmp.ParamValue{Name: obj + "TestFileLength", Value: strconv.FormatInt(fileLength, 10), Type: "xsd:unsignedInt"})
	}
	if iface != "" {
		vals = append(vals, cwmp.ParamValue{Name: obj + "Interface", Value: iface, Type: "xsd:string"})
	}
	if dscp != nil {
		vals = append(vals, cwmp.ParamValue{Name: obj + "DSCP", Value: strconv.Itoa(*dscp), Type: "xsd:unsignedInt"})
	}
	if prio != nil {
		vals = append(vals, cwmp.ParamValue{Name: obj + "EthernetPriority", Value: strconv.Itoa(*prio), Type: "xsd:unsignedInt"})
	}
	if conns > 0 && hasConns {
		vals = append(vals, cwmp.ParamValue{Name: obj + "NumberOfConnections", Value: strconv.Itoa(conns), Type: "xsd:unsignedInt"})
	}
	return vals
}

// diagRead is the result read after 8 DIAGNOSTICS COMPLETE: ping reads its
// fixed leaves, a transfer test reads its whole object, since the leaf set
// differs per vendor and one missing named leaf faults the GPV.
func diagRead(root, name string) ([]string, error) {
	if name == "ping" {
		obj, err := pingObject(root)
		if err != nil {
			return nil, err
		}
		return pingResultNames(obj), nil
	}
	obj, err := transferObject(root, name)
	if err != nil {
		return nil, err
	}
	return []string{obj}, nil
}

// diagResult maps the result read into the task result. ok is the device's
// success state: Complete for ping, Completed for TR-143.
func diagResult(root, name string, params []cwmp.ParamValue) (state string, ok bool, res map[string]any, err error) {
	if name == "ping" {
		obj, err := pingObject(root)
		if err != nil {
			return "", false, nil, err
		}
		state, res := pingResult(obj, params)
		return state, state == "Complete", res, nil
	}
	obj, err := transferObject(root, name)
	if err != nil {
		return "", false, nil, err
	}
	state, res = transferResult(obj, name, params)
	return state, state == "Completed", res, nil
}

// transferResult reads a TR-143 object into the speed-test result shape. raw
// keys are relative to the object, so nested per-connection rows keep their
// path and do not collide with the top-level leaves.
func transferResult(obj, name string, params []cwmp.ParamValue) (string, map[string]any) {
	raw := make(map[string]string, len(params))
	for _, p := range params {
		raw[strings.TrimPrefix(p.Name, obj)] = p.Value
	}
	bytesLeaf, totalLeaf := "TestBytesReceived", "TotalBytesReceived"
	if name == "upload_test" {
		bytesLeaf, totalLeaf = "TestFileLength", "TotalBytesSent"
	}
	n, _ := strconv.ParseInt(raw[bytesLeaf], 10, 64)
	res := map[string]any{
		"state":                  raw["DiagnosticsState"],
		"rom_time":               raw["ROMTime"],
		"bom_time":               raw["BOMTime"],
		"eom_time":               raw["EOMTime"],
		"tcp_open_request_time":  raw["TCPOpenRequestTime"],
		"tcp_open_response_time": raw["TCPOpenResponseTime"],
		"bytes":                  n,
		"ip_address_used":        raw["IPAddressUsed"],
		"raw":                    raw,
	}
	if v, ok := raw[totalLeaf]; ok {
		if total, err := strconv.ParseInt(v, 10, 64); err == nil {
			res["total_bytes"] = total
		}
	}
	d := transferDuration(raw["BOMTime"], raw["EOMTime"])
	res["duration_ms"] = d.Milliseconds()
	res["throughput_bps"] = throughput(n, d)
	return raw["DiagnosticsState"], res
}

// transferDuration is EOM - BOM, or 0 when either is unparseable or the span
// is not positive (devices report 0001-01-01T00:00:00Z for "unknown").
func transferDuration(bom, eom string) time.Duration {
	b, ok1 := parseDiagTime(bom)
	e, ok2 := parseDiagTime(eom)
	if !ok1 || !ok2 || !e.After(b) {
		return 0
	}
	return e.Sub(b)
}

// parseDiagTime reads a TR-069 dateTime: any fractional width, with Z, an
// offset, or no zone at all (taken as UTC).
func parseDiagTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// throughput is bits per second over the measured span, rounded.
func throughput(n int64, d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64(math.Round(float64(n) * 8 / d.Seconds()))
}
