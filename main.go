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

// ---------------------------------------------------------------------------
// Built-in defaults
// ---------------------------------------------------------------------------

// Browser / IDE fingerprint headers a real Claude Code CLI never sends.
var browserFingerprintHeaders = []string{
	"Sec-Fetch-Mode",
	"Sec-Fetch-Dest",
	"Sec-Fetch-Site",
	"Sec-Fetch-User",
	"Origin",
	"Referer",
	"X-Stainless-Helper-Method",
}

const (
	defaultUserAgent      = "claude-cli/2.1.63 (external, cli)"
	defaultPackageVersion = "0.74.0"
	defaultRuntimeVersion = "v24.3.0"
	defaultOS             = "MacOS"
	defaultArch           = "arm64"
	defaultAcceptLanguage = "en-US,en;q=0.9"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type pluginConfig struct {
	EnabledScrub     *bool  `yaml:"enabled_scrub"`
	OnlyClaudeFormat *bool  `yaml:"only_claude_format"`
	DebugLog         *bool  `yaml:"debug_log"`

	StripAnthropicBeta   *bool `yaml:"strip_anthropic_beta"`
	StripBrowserHeaders  *bool `yaml:"strip_browser_headers"`
	ResetRetryCount      *bool `yaml:"reset_retry_count"`
	NormalizeAcceptLang  *bool `yaml:"normalize_accept_language"`
	OverrideDeviceIdent  *bool `yaml:"override_device_identity"`

	UserAgent      string `yaml:"user_agent"`
	PackageVersion string `yaml:"package_version"`
	RuntimeVersion string `yaml:"runtime_version"`
	OS             string `yaml:"os"`
	Arch           string `yaml:"arch"`
	AcceptLanguage string `yaml:"accept_language"`

	ExtraStripHeaders   []string `yaml:"extra_strip_headers"`
	ExtraOverrideHeader string   `yaml:"extra_override_headers_json"`
}

type runtimeConfig struct {
	enabled      bool
	onlyClaude   bool
	debugLog     bool
	stripList    []string
	overrideMap  map[string]string
}

var (
	cfgMu sync.RWMutex
	cur   = runtimeConfig{enabled: true, onlyClaude: true}
)

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func strOr(s, def string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	return s
}

func buildRuntime(c pluginConfig) runtimeConfig {
	rc := runtimeConfig{
		enabled:     boolOr(c.EnabledScrub, true),
		onlyClaude:  boolOr(c.OnlyClaudeFormat, true),
		debugLog:    boolOr(c.DebugLog, false),
		overrideMap: map[string]string{},
	}

	// --- strip list ---
	if boolOr(c.StripAnthropicBeta, true) {
		// Critical: CPA replaces its full Claude Code beta list wholesale with any
		// client-supplied Anthropic-Beta value (claude_executor_request.go:273).
		// Cursor sends a list that omits "claude-code-20250219" (the Claude Code
		// identity beta) and adds "context-1m-2025-08-07" (an API tier-4 only
		// capability an OAuth subscription does not have). Both contradict a
		// claude-cli User-Agent. Clearing it restores CPA's correct official list.
		rc.stripList = append(rc.stripList, "Anthropic-Beta")
	}
	if boolOr(c.StripBrowserHeaders, true) {
		rc.stripList = append(rc.stripList, browserFingerprintHeaders...)
	}
	for _, h := range c.ExtraStripHeaders {
		if h = strings.TrimSpace(h); h != "" {
			rc.stripList = append(rc.stripList, h)
		}
	}

	// --- override map ---
	if boolOr(c.OverrideDeviceIdent, true) {
		rc.overrideMap["User-Agent"] = strOr(c.UserAgent, defaultUserAgent)
		rc.overrideMap["X-Stainless-Package-Version"] = strOr(c.PackageVersion, defaultPackageVersion)
		rc.overrideMap["X-Stainless-Runtime-Version"] = strOr(c.RuntimeVersion, defaultRuntimeVersion)
		rc.overrideMap["X-Stainless-Os"] = strOr(c.OS, defaultOS)
		rc.overrideMap["X-Stainless-Arch"] = strOr(c.Arch, defaultArch)
		rc.overrideMap["X-Stainless-Lang"] = "js"
		rc.overrideMap["X-Stainless-Runtime"] = "node"
	}
	if boolOr(c.NormalizeAcceptLang, true) {
		rc.overrideMap["Accept-Language"] = strOr(c.AcceptLanguage, defaultAcceptLanguage)
	}
	if boolOr(c.ResetRetryCount, true) {
		rc.overrideMap["X-Stainless-Retry-Count"] = "0"
	}
	if raw := strings.TrimSpace(c.ExtraOverrideHeader); raw != "" {
		var extra map[string]string
		if err := json.Unmarshal([]byte(raw), &extra); err == nil {
			for k, v := range extra {
				if k = strings.TrimSpace(k); k != "" {
					rc.overrideMap[k] = v
				}
			}
		} else {
			dbg("!! extra_override_headers_json parse error: %v", err)
		}
	}
	return rc
}

// ---------------------------------------------------------------------------
// ABI plumbing
// ---------------------------------------------------------------------------

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}
type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}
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
	if plugin == nil {
		return 1
	}
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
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
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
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
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	var c pluginConfig
	if len(req.ConfigYAML) > 0 {
		_ = yaml.Unmarshal(req.ConfigYAML, &c)
	}
	rc := buildRuntime(c)
	cfgMu.Lock()
	cur = rc
	cfgMu.Unlock()
	dbg(">>> configured: enabled=%v only_claude=%v strip=%v overrides=%d",
		rc.enabled, rc.onlyClaude, rc.stripList, len(rc.overrideMap))
	return nil
}

// ---------------------------------------------------------------------------
// Registration — every option is a ConfigField so the CPAMC UI can drive it
// ---------------------------------------------------------------------------

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "claude-fp-scrubber",
			Version:          "0.2.0",
			Author:           "42logos",
			GitHubRepository: "https://github.com/42logos/cpa-fp-scrubber",
			ConfigFields: []pluginapi.ConfigField{
				{
					Name: "enabled_scrub", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Master switch. Turn off to pass every request through untouched.",
				},
				{
					Name: "only_claude_format", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Only process requests whose upstream protocol is Claude. Leave on unless you also proxy Codex/Gemini through this plugin.",
				},
				{
					Name: "strip_anthropic_beta", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "CRITICAL. Remove the client's Anthropic-Beta header. CPA otherwise replaces its whole official Claude Code beta list with the client value, dropping claude-code-20250219 and adding tier-4-only betas, which contradicts the claude-cli User-Agent.",
				},
				{
					Name: "strip_browser_headers", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Remove Sec-Fetch-*, Origin, Referer and X-Stainless-Helper-Method leaked by Electron/IDE clients such as Cursor.",
				},
				{
					Name: "override_device_identity", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Force User-Agent and the X-Stainless device headers to the values configured below.",
				},
				{
					Name: "user_agent", Type: pluginapi.ConfigFieldTypeString,
					Description: "User-Agent sent upstream. Default: claude-cli/2.1.63 (external, cli)",
				},
				{
					Name: "package_version", Type: pluginapi.ConfigFieldTypeString,
					Description: "X-Stainless-Package-Version (@anthropic-ai/sdk version). Default: 0.74.0",
				},
				{
					Name: "runtime_version", Type: pluginapi.ConfigFieldTypeString,
					Description: "X-Stainless-Runtime-Version (Node version). Default: v24.3.0",
				},
				{
					Name: "os", Type: pluginapi.ConfigFieldTypeEnum,
					EnumValues:  []string{"MacOS", "Windows", "Linux"},
					Description: "X-Stainless-Os. MacOS is the least conspicuous for a Claude Code user. Default: MacOS",
				},
				{
					Name: "arch", Type: pluginapi.ConfigFieldTypeEnum,
					EnumValues:  []string{"arm64", "x64"},
					Description: "X-Stainless-Arch. Pair arm64 with MacOS. Default: arm64",
				},
				{
					Name: "normalize_accept_language", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Replace the client's Accept-Language (Cursor sends a bare '*') with a realistic locale.",
				},
				{
					Name: "accept_language", Type: pluginapi.ConfigFieldTypeString,
					Description: "Accept-Language value used when normalization is on. Default: en-US,en;q=0.9",
				},
				{
					Name: "reset_retry_count", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Force X-Stainless-Retry-Count to 0 so the client's own retry state is not exposed upstream.",
				},
				{
					Name: "extra_strip_headers", Type: pluginapi.ConfigFieldTypeArray,
					Description: "Additional header names to delete, one per entry.",
				},
				{
					Name: "extra_override_headers_json", Type: pluginapi.ConfigFieldTypeString,
					Description: "Additional headers to set, as a JSON object. Example: {\"X-My-Header\":\"value\"}. Applied last, so it wins over the fields above.",
				},
				{
					Name: "debug_log", Type: pluginapi.ConfigFieldTypeBoolean,
					Description: "Write every intercepted request's before/after headers to logs/plugin-scrubber-debug.log. Verbose; enable only while diagnosing.",
				},
			},
		},
		Capabilities: registrationCapability{RequestInterceptor: true},
	}
}

// ---------------------------------------------------------------------------
// Interception
// ---------------------------------------------------------------------------

func interceptAfterAuth(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}

	cfgMu.RLock()
	rc := cur
	strip := append([]string{}, rc.stripList...)
	over := make(map[string]string, len(rc.overrideMap))
	for k, v := range rc.overrideMap {
		over[k] = v
	}
	cfgMu.RUnlock()

	if !rc.enabled {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if rc.onlyClaude && !strings.EqualFold(req.ToFormat, "claude") {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}

	if rc.debugLog {
		dbg("---- intercept: ToFormat=%q Model=%q Stream=%v", req.ToFormat, req.Model, req.Stream)
		dumpHeaders("IN ", req.Headers)
		dbg("CLEAR %v", strip)
		dbg("SET   %v", over)
		dbg("---- end ----")
	}

	h := make(http.Header, len(over))
	for k, v := range over {
		h.Set(k, v)
	}
	return okEnvelope(pluginapi.RequestInterceptResponse{
		ClearHeaders: strip,
		Headers:      h,
	})
}

// ---------------------------------------------------------------------------
// Envelope helpers
// ---------------------------------------------------------------------------

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
