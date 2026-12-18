//go:build cgo

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Run in a separate process. Loading another Go runtime into the test binary
// would not exercise the same boundary as a native CPA host.
func TestNativeABI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a shared library and a native host")
	}
	dir := t.TempDir()
	ext, exe := ".so", ""
	switch runtime.GOOS {
	case "darwin":
		ext = ".dylib"
	case "windows":
		ext, exe = ".dll", ".exe"
	}
	lib, host := pluginID+ext, filepath.Join(dir, "probe"+exe)
	run := func(cmd *exec.Cmd) []byte {
		t.Helper()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%.500s", cmd.Args, err, out)
		}
		return out
	}
	run(exec.Command("go", "build", "-trimpath", "-buildmode=c-shared", "-o", filepath.Join(dir, lib), "."))
	cc := strings.Fields(strings.TrimSpace(string(run(exec.Command("go", "env", "CC")))))
	args := append(cc[1:], "-std=c11", "-o", host, "testdata/abi_probe.c")
	if runtime.GOOS == "linux" {
		args = append(args, "-ldl")
	}
	run(exec.Command(cc[0], args...))
	if err := os.Mkdir(filepath.Join(dir, "mappings"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mappings", "one.json"), []byte(`{"original":"alias"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	call := func(method string, req any) {
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		input.WriteString(method + "\t" + string(raw) + "\n")
	}
	schemas := []uint32{12, 13, 15, 16}
	for _, schema := range schemas {
		method := "plugin.register"
		if schema != 12 {
			method = "plugin.reconfigure"
		}
		call(method, lifecycleRequest{SchemaVersion: schema, ConfigYAML: []byte("config_path: mappings\n")})
	}
	call("management.register", struct{}{})
	call("management.handle", pluginapi.ManagementRequest{Method: "GET", Path: resourceSettingsPath})
	call("request.intercept_before", pluginapi.RequestInterceptRequest{RequestID: "sample", SourceFormat: protocolOpenAIResponses, Body: []byte(`{"input":"original"}`)})
	call("response.intercept_after", pluginapi.ResponseInterceptRequest{RequestID: "sample", SourceFormat: protocolOpenAIResponses, Kind: pluginapi.ResponseInterceptKindExecution, Body: []byte(`{"output_text":"alias"}`)})
	call("request.complete", pluginapi.RequestCompletion{RequestID: "sample"})
	call("plugin.shutdown", struct{}{})
	cmd := exec.Command(host, "./"+lib)
	cmd.Dir, cmd.Stdin = dir, &input
	out := bytes.Split(bytes.TrimSpace(run(cmd)), []byte("\n"))
	base := len(schemas)
	if len(out) != base+6 {
		t.Fatalf("expected %d RPC results, got %d", base+6, len(out))
	}
	for i, wantSchema := range schemas {
		reg := decodeEnvelopeResult[registration](t, out[i])
		wantOmit := wantSchema >= 13
		if reg.SchemaVersion != wantSchema || !reg.Capabilities.ManagementAPI || reg.Metadata.Version != pluginVersion ||
			reg.Capabilities.ResponseInterceptorOmitRequestBodies != wantOmit ||
			reg.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit != wantOmit {
			t.Fatal(reg)
		}
	}
	menu := decodeEnvelopeResult[nativeManagementRegistration](t, out[base])
	page := decodeEnvelopeResult[pluginapi.ManagementResponse](t, out[base+1])
	if len(menu.Resources) != 1 || page.StatusCode != 200 || !bytes.Equal(page.Body, managementPage) {
		t.Fatal("embedded settings page mismatch")
	}
	req := decodeEnvelopeResult[pluginapi.RequestInterceptResponse](t, out[base+2])
	resp := decodeEnvelopeResult[pluginapi.ResponseInterceptResponse](t, out[base+3])
	requireJSONEqual(t, req.Body, `{"input":"alias"}`)
	requireJSONEqual(t, resp.Body, `{"output_text":"original"}`)
	for _, raw := range out[base+4:] {
		decodeEnvelopeResult[struct{}](t, raw)
	}
}
