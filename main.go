package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef struct { uint32_t abi_version; void* host_ctx; void* call; void* free_buffer; } cliproxy_host_api;
typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);
typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
*/
import "C"

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

// Headers to strip unconditionally (browser/Cursor fingerprint leaks)
var defaultStripHeaders = []string{
	// Critical: CPA replaces its full Claude Code beta list wholesale with the
	// client-supplied Anthropic-Beta value. Cursor sends a list that omits
	// "claude-code-20250219" (the Claude Code identity beta) and adds
	// "context-1m-2025-08-07" (an API tier-4 only capability that an OAuth Max
	// subscription does not have). Both contradict a claude-cli User-Agent.
	// Clearing it makes CPA fall back to its correct official beta list.
	"Anthropic-Beta",
	"Sec-Fetch-Mode",
	"Sec-Fetch-Dest",
	"Sec-Fetch-Site",
	"Sec-Fetch-User",
	"Origin",
	"Referer",
	"X-Stainless-Helper-Method",
}

// Headers to force-override (default values, config can override)
var defaultOverrideHeaders = map[string]string{
	"Accept-Language":             "en-US,en;q=0.9",
	"X-Stainless-Retry-Count":     "0",
	"User-Agent":                  "claude-cli/2.1.63 (external, cli)",
	"X-Stainless-Package-Version": "0.74.0",
	"X-Stainless-Runtime-Version": "v24.3.0",
	"X-Stainless-Os":              "MacOS",
	"X-Stainless-Arch":            "arm64",
	"X-Stainless-Lang":            "js",
	"X-Stainless-Runtime":         "node",
}

type pluginConfig struct {
	Enabled           bool              `yaml:"enabled_scrub"`
	Strip             []string          `yaml:"strip_headers"`
	Overrides         map[string]string `yaml:"override_headers"`
	OnlyClaudeFormat  bool              `yaml:"only_claude_format"`
}

var (
	cfgMu     sync.RWMutex
	stripList []string
	overrideMap map[string]string
	enabled     bool = true
	onlyClaude  bool = true
)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}
type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type lifecycleRequest struct { ConfigYAML []byte `json:"config_yaml"` }
type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}
type registrationCapability struct {
	RequestInterceptor bool `json:"request_interceptor"`
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(_ *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil { return 1 }
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil { response.ptr = nil; response.len = 0 }
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var reqBytes []byte
	if request != nil && requestLen > 0 {
		reqBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, err := handleMethod(C.GoString(method), reqBytes)
	if err != nil {
		writeResponse(response, errorEnvelope("plugin_error", err.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil { C.free(ptr) }
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil { return nil, err }
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodRequestInterceptAfter:
		return interceptAfterAuth(request)
	case pluginabi.MethodRequestInterceptBefore:
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func configure(raw []byte) error {
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil { return err }
	}
	cfg := pluginConfig{ Enabled: true, OnlyClaudeFormat: true }
	if len(req.ConfigYAML) > 0 {
		_ = yaml.Unmarshal(req.ConfigYAML, &cfg)
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	enabled = cfg.Enabled
	onlyClaude = cfg.OnlyClaudeFormat
	if len(cfg.Strip) > 0 {
		stripList = cfg.Strip
	} else {
		stripList = append([]string{}, defaultStripHeaders...)
	}
	overrideMap = map[string]string{}
	for k, v := range defaultOverrideHeaders { overrideMap[k] = v }
	for k, v := range cfg.Overrides { overrideMap[k] = v }
	dbg(">>> claude-fp-scrubber configured: enabled=%v only_claude=%v strip=%v", enabled, onlyClaude, stripList)
	return nil
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:    "claude-fp-scrubber",
			Version: "0.1.0",
			Author:  "42logos",
			GitHubRepository: "https://github.com/42logos/cpa-fp-scrubber",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "enabled_scrub", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Enable header scrubbing"},
				{Name: "only_claude_format", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Restrict to ToFormat==claude"},
			},
		},
		Capabilities: registrationCapability{RequestInterceptor: true},
	}
}

func interceptAfterAuth(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil { return nil, err }
	dbg("---- InterceptAfterAuth called: ToFormat=%q Model=%q Stream=%v", req.ToFormat, req.Model, req.Stream)
	dumpHeaders("IN ", req.Headers)
	cfgMu.RLock()
	on := enabled
	oc := onlyClaude
	sl := append([]string{}, stripList...)
	om := map[string]string{}; for k, v := range overrideMap { om[k] = v }
	cfgMu.RUnlock()

	if !on { return okEnvelope(pluginapi.RequestInterceptResponse{}) }
	if oc && !strings.EqualFold(req.ToFormat, "claude") {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	h := make(http.Header)
	for k, v := range om { h.Set(k, v) }
	dbg("CLEAR %v", sl)
	dumpHeaders("SET ", h)
	dbg("---- end ----")
	return okEnvelope(pluginapi.RequestInterceptResponse{
		ClearHeaders: sl,
		Headers:      h,
	})
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil { return nil, err }
	return json.Marshal(envelope{OK: true, Result: raw})
}
func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}
func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 { return }
	ptr := C.CBytes(raw)
	if ptr == nil { return }
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
