/*
Copyright Coraza Kubernetes Operator contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package validation provides Coraza validation helpers for rule text.
package validation

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/experimental"

	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/memfs"
)

// validationTrailer pins the validation WAF's audit writer to a stream. Coraza
// opens the SecAuditLog target while compiling a WAF, regardless of
// SecAuditEngine, and the resulting writer is not reachable from the public WAF
// interface, so nothing can close it: a file target such as /dev/null leaks one
// descriptor per validation. The serial writer special-cases the streams and
// opens no descriptor at all. SecAuditLogType is pinned so a tenant Concurrent
// or Syslog writer cannot open one either. The delivered configuration is
// unaffected.
const validationTrailer = "\nSecAuditLogType Serial\nSecAuditLog /dev/stdout"

// BuildWAFConfig returns a validation WAF config whose root filesystem is
// always in-memory. Coraza falls back to io.OSFS when no root is set, so tenant
// rule text could otherwise read operator files (an Include of the ServiceAccount
// token leaks it through the compilation error into tenant-readable status).
// Embedded CRS Include and @pmFromFile targets are stubbed, in the rule text
// and in every RuleData file it Includes, so Coraza can compile references the
// plugin resolves from its embedded filesystem. A patch directive that tunes a
// CRS rule by ID gets a stand-in rule unless it precedes the crs/ Include,
// which is rejected as the module would reject it at load time.
func BuildWAFConfig(rules string, dataFiles map[string][]byte) coraza.WAFConfig {
	mfs := memfs.NewMemFS()
	for name, data := range dataFiles {
		mfs.WriteFile(name, data)
	}
	for _, target := range validationStubTargets(rules, dataFiles) {
		if _, ok := dataFiles[target]; !ok {
			mfs.WriteFile(target, nil)
		}
	}
	return coraza.NewWAFConfig().WithDirectives(compiledDirectives(rules, dataFiles)).WithRootFS(mfs)
}

// compiledDirectives is the rule text BuildWAFConfig compiles: the CRS tuning
// stand-in rules, the rules and the validation trailer.
func compiledDirectives(rules string, dataFiles map[string][]byte) string {
	if standIns := crsTuningStandInRules(rules, dataFiles); standIns != "" {
		rules = standIns + rules
	}
	return rules + validationTrailer
}

// CloseWAF releases a validation WAF. Coraza registers the WAF's compiled-pattern
// memoizer at NewWAF and only Close releases it, so every validation build must
// call this or leak its entry.
func CloseWAF(waf coraza.WAF) {
	if closer, ok := waf.(experimental.WAFCloser); ok {
		_ = closer.Close()
	}
}

// validationStubTargets returns the embedded CRS Include and @pmFromFile data
// files the plugin resolves from its own filesystem. Coraza parses an included
// RuleData file as rule text, so its CRS Include and @pmf targets must be
// stubbed too: follow the include chain exactly as Coraza does, relative to the
// including file's directory.
func validationStubTargets(rules string, dataFiles map[string][]byte) []string {
	var targets []string
	_ = forEachRuleText(rules, dataFiles, func(_, text string) error {
		targets = append(targets, crsIncludeTargets(text)...)
		targets = append(targets, embeddedDataTargets(text)...)
		return nil
	})
	return targets
}

// forEachRuleText calls fn on the rule text and then on every RuleData file it
// Includes, once each, resolving a nested Include relative to the including
// file's directory as Coraza does. name is empty for the rule text itself.
func forEachRuleText(rules string, dataFiles map[string][]byte, fn func(name, text string) error) error {
	seen := make(map[string]struct{}, len(dataFiles))
	queue := []struct{ name, text string }{{text: rules}}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if err := fn(current.name, current.text); err != nil {
			return err
		}
		for _, include := range ruleDataIncludeNames(current.text) {
			name := path.Join(path.Dir(current.name), include)
			if _, ok := seen[name]; ok {
				continue
			}
			data, ok := dataFiles[name]
			if !ok {
				continue
			}
			seen[name] = struct{}{}
			queue = append(queue, struct{ name, text string }{name: name, text: string(data)})
		}
	}
	return nil
}

// includeTarget returns the Include argument exactly as Coraza's evaluateLine
// produces it: the text after the first single space, with every leading and
// trailing double quote stripped when the argument is wholly quoted and at
// least three bytes long (strings.Trim, never a single quote). FromFile decides
// glob vs literal on this value: it expands a glob with the argument untrimmed
// and trims only the literal name it opens (internal/seclang/parser.go). The
// guard and the stubs must agree with that, or they resolve a name the plugin
// reads under a different one: the guard then never scans the included file,
// and Coraza still opens it.
func includeTarget(arg string) string {
	if len(arg) >= 3 && arg[0] == '"' && arg[len(arg)-1] == '"' {
		return strings.Trim(arg, "\"")
	}
	return arg
}

// ruleDataIncludeNames returns the RuleData file names a rule text Includes.
// Aliases, globs, embedded CRS paths and filesystem paths are omitted: aliases
// and unsupported globs are rejected, CRS paths are handled as embedded files,
// and filesystem paths are rejected before compilation.
func ruleDataIncludeNames(rules string) []string {
	var names []string
	for line := range strings.SplitSeq(joinActiveRuleLines(rules), "\n") {
		if name, ok := ruleDataIncludeName(line); ok {
			names = append(names, name)
		}
	}
	return names
}

// ruleDataIncludeName returns the RuleData file name a directive Includes, as
// ruleDataIncludeNames reads it.
func ruleDataIncludeName(line string) (string, bool) {
	match := includePattern.FindStringSubmatch(line)
	if match == nil {
		return "", false
	}
	target := includeTarget(match[1])
	if isGlob(target) {
		return "", false
	}
	target = strings.TrimSpace(target)
	if isOSPath(target) || strings.HasPrefix(target, "@") || strings.HasPrefix(target, "crs/") {
		return "", false
	}
	return path.Clean(target), true
}

// crsIncludeTargets returns the embedded CRS Include targets resolved by the
// plugin at runtime, so validation can stub them.
func crsIncludeTargets(rules string) []string {
	var targets []string
	for line := range strings.SplitSeq(joinActiveRuleLines(rules), "\n") {
		match := includePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		target := strings.TrimSpace(includeTarget(match[1]))
		if isGlob(target) {
			if target == "crs/rules/*.conf" {
				targets = append(targets, "crs/rules/000-stub.conf")
			}
			continue
		}
		if isRuntimeResolvedPath(target) {
			targets = append(targets, target)
		}
	}
	return targets
}

// embeddedDataTargets returns the @pmFromFile targets the plugin resolves from
// its embedded CRS tree, so validation can stub them.
func embeddedDataTargets(rules string) []string {
	var targets []string
	for _, match := range pmFromFilePattern.FindAllStringSubmatch(joinActiveRuleLines(rules), -1) {
		if len(match) < 3 {
			continue
		}
		target := path.Clean(strings.Trim(strings.TrimSpace(match[2]), `"'`))
		if isEmbeddedDataPath(target) {
			targets = append(targets, target)
		}
	}
	return targets
}

// missingFileWrappedPattern matches a missing-file read error whose error chain
// is lost because Coraza wraps it with %s instead of %w ("failed to readfile:
// open <path>: file does not exist").
var missingFileWrappedPattern = regexp.MustCompile(`failed to readfile: open (.+?): (?:file does not exist|no such file or directory)`)

// ExtractMissingFilePath returns the path from a missing-file error. It walks
// the error chain for *fs.PathError with fs.ErrNotExist and falls back to the
// text Coraza produces when it wraps the read error with %s.
func ExtractMissingFilePath(err error) (string, bool) {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && errors.Is(pathErr.Err, fs.ErrNotExist) {
		return pathErr.Path, true
	}
	if match := missingFileWrappedPattern.FindStringSubmatch(err.Error()); match != nil {
		return match[1], true
	}
	return "", false
}

// ExtractMissingFileBasename extracts the base filename from a missing-file
// error. See ExtractMissingFilePath.
func ExtractMissingFileBasename(err error) (string, bool) {
	name, ok := ExtractMissingFilePath(err)
	if !ok {
		return "", false
	}
	return filepath.Base(name), true
}

// isRuntimeResolvedPath reports whether the CRS-enabled plugin resolves the
// Include target from its embedded filesystem.
func isRuntimeResolvedPath(target string) bool {
	if rel, ok := strings.CutPrefix(target, "crs/"); ok {
		// coraza-rs embeds the pinned CRS under crs/: the setup file and the
		// rule files in crs/rules/. Only .conf files are rule text.
		if target == "crs/crs-setup.conf" {
			return true
		}
		if rel == "rules/*.conf" {
			return true
		}
		return strings.HasPrefix(rel, "rules/") && strings.HasSuffix(rel, ".conf") && !isGlob(rel)
	}
	return false
}

// isGlob reports whether elem contains a glob metacharacter. Coraza expands
// Include targets with fs.Glob, whose pattern syntax uses these characters.
func isGlob(elem string) bool {
	return strings.ContainsAny(elem, `*?[\`)
}

// isOSPath reports whether path addresses the operator's filesystem instead of
// a RuleData file name (absolute, parent-relative anywhere in the path, Windows
// volume or UNC). Such paths are always rejected: only RuleData names and
// embedded CRS paths may be referenced.
func isOSPath(target string) bool {
	if target == "" {
		return false
	}
	p := strings.ReplaceAll(target, `\`, "/")
	if strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':') { // /... or C:\...
		return true
	}
	for elem := range strings.SplitSeq(p, "/") {
		if elem == ".." {
			return true
		}
	}
	return false
}

// SanitizeErrorMessage replaces filesystem paths in missing-file errors with
// just the base filename to prevent disclosure of container-internal paths.
func SanitizeErrorMessage(err error) error {
	if basename, ok := ExtractMissingFileBasename(err); ok {
		return fmt.Errorf("open %s: data does not exist", basename)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("validation failed: referenced file does not exist (path redacted)")
	}
	return err
}

// ShouldSkipMissingFileError reports whether a missing-file validation error
// should be skipped. An embedded CRS Include is skipped because the plugin's
// filesystem resolves it. Otherwise, when dataFiles is nil (RuleSource
// reconciler path, no RuleSet-scoped RuleData merged), any missing-file error
// is skipped so aggregate RuleSet validation
// remains authoritative for Include targets and @pmFromFile. When dataFiles is
// non-nil, the error is skipped only if basename exists in the map (use an
// empty non-nil map to require resolution without providing files).
func ShouldSkipMissingFileError(err error, dataFiles map[string][]byte) bool {
	name, ok := ExtractMissingFilePath(err)
	if !ok {
		return false
	}
	if isRuntimeResolvedPath(name) {
		return true
	}
	if dataFiles == nil {
		return true
	}
	_, exists := dataFiles[filepath.Base(name)]
	return exists
}

// includePattern matches an Include directive and its whole argument in rule
// text already normalised by joinActiveRuleLines. Coraza cuts the line at the
// first single space and reads the rest as the argument, so only that literal
// space starts it: a tab after "include" is an unknown directive to Coraza, and
// the guard must not resolve it as an Include.
var includePattern = regexp.MustCompile(`(?i)^include (.+)$`)

// forbiddenDirectivePattern matches directives that make Coraza open or create a
// host file while compiling a WAF, regardless of the in-memory root filesystem.
// SecDebugLogLevel is deliberately not matched: it only sets a verbosity and
// opens nothing. SecAuditLog is rejected separately: envoy-coraza has no audit
// sink and rejects any policy that names one.
var forbiddenDirectivePattern = regexp.MustCompile(`(?i)^(secdebuglog|secuploaddir)(?:[ \t]|$)`)

// auditLogPattern matches SecAuditLog and its argument exactly as Coraza passes
// it to the audit writer: the rest of the line after the first space.
// SecAuditLogType is not matched: "secauditlog" must be followed by a space or
// the end of line.
var auditLogPattern = regexp.MustCompile(`(?i)^secauditlog(?: (.*))?$`)

// uploadKeepFilesPattern matches SecUploadKeepFiles and its value. Only "Off" is
// accepted: every other value keeps uploaded files on disk, and the plugin has
// no upload directory.
var uploadKeepFilesPattern = regexp.MustCompile(`(?i)^secuploadkeepfiles(?:[ \t]+(\S+))?`)

// auditLogTypePattern matches SecAuditLogType and its value. envoy-coraza
// rejects every type except Serial, because it has no native audit sink.
var auditLogTypePattern = regexp.MustCompile(`(?i)^secauditlogtype(?:[ \t]+(\S+))?`)

// requestBodyLimitPattern matches SecRequestBodyLimit and its byte count.
// envoy-coraza caps the effective request body at its 16 MiB WASM ceiling.
var requestBodyLimitPattern = regexp.MustCompile(`(?i)^secrequestbodylimit[ \t]+(\S+)`)

// requestBodyAccessPattern matches SecRequestBodyAccess and its value. Coraza
// enables body inspection only for "On".
var requestBodyAccessPattern = regexp.MustCompile(`(?i)^secrequestbodyaccess[ \t]+(\S+)`)

// MaxRequestBodyLimit is envoy-coraza's WASM request-body ceiling.
const MaxRequestBodyLimit = 16 << 20

// checkHostDirective rejects directive values envoy-coraza's WASM host cannot
// compile: any audit type other than Serial, and a request-body limit or
// in-memory limit outside (0, 16 MiB]. These are per-line facts, so the check
// never needs other files.
func checkHostDirective(line string) error {
	if match := auditLogTypePattern.FindStringSubmatch(line); match != nil {
		if len(match) < 2 || !strings.EqualFold(strings.Trim(match[1], `"'`), "serial") {
			return errors.New("SecAuditLogType is only supported as Serial by envoy-coraza: replace Concurrent, Syslog, or Https with Serial")
		}
	}
	if match := requestBodyLimitPattern.FindStringSubmatch(line); match != nil {
		return checkBodyByteCount("SecRequestBodyLimit", match[1])
	}
	// Coraza rejects an explicit 0, and the plugin refuses any value other than
	// the effective SecRequestBodyLimit, which is at most 16 MiB.
	if match := inMemoryLimitPattern.FindStringSubmatch(line); match != nil {
		return checkBodyByteCount("SecRequestBodyInMemoryLimit", match[1])
	}
	return nil
}

// checkBodyByteCount checks that value is an integer byte count in (0, 16 MiB].
func checkBodyByteCount(directive, value string) error {
	limit, err := strconv.ParseInt(strings.Trim(value, `"'`), 10, 64)
	if err != nil {
		return fmt.Errorf("%s must be an integer byte count", directive)
	}
	if limit <= 0 {
		return fmt.Errorf("%s must be positive", directive)
	}
	if limit > MaxRequestBodyLimit {
		return fmt.Errorf("%s %d exceeds the envoy-coraza WASM cap of %d bytes", directive, limit, MaxRequestBodyLimit)
	}
	return nil
}

// inMemoryLimitPattern matches SecRequestBodyInMemoryLimit and its byte count.
var inMemoryLimitPattern = regexp.MustCompile(`(?i)^secrequestbodyinmemorylimit[ \t]+(\S+)`)

// bodyDirectives holds the values the request-body directives of a policy end
// with, lower-cased and unquoted.
type bodyDirectives struct {
	access, limit, inMemory string
	// limitSet and inMemorySet report that a SecRequestBodyLimit or a
	// SecRequestBodyInMemoryLimit is visible in the rule text or a RuleData file it includes.
	limitSet, inMemorySet bool
}

// bodyValue is the last value of one directive and whether anything set it.
type bodyValue struct {
	value string
	set   bool
}

// bodyEffect is what a text leaves behind for each request-body directive,
// nested Includes counted.
type bodyEffect struct{ access, limit, inMemory bodyValue }

// overlay applies the directives o sets on top of e.
func (e *bodyEffect) overlay(o bodyEffect) {
	if o.access.set {
		e.access = o.access
	}
	if o.limit.set {
		e.limit = o.limit
	}
	if o.inMemory.set {
		e.inMemory = o.inMemory
	}
}

// effectiveBodyDirectives walks rules and the RuleData files they Include, in
// the order Coraza compiles them, and returns the request-body directives the
// plugin ends up with. envoy-coraza sets SecRequestBodyAccess On and
// SecRequestBodyLimit at its WASM ceiling before the policy's own directives,
// and the core leaves SecRequestBodyInMemoryLimit at 0, so the walk starts from
// those values and the last directive wins. crs/ includes stay opaque: the
// operator cannot see the bundled tree, so a directive defined only there is
// not credited.
//
// Coraza reads a file again every time it is included, so a file's directives
// apply at every Include of it. Each file is walked once and its effect is
// reused at each Include site, which keeps the walk linear.
func effectiveBodyDirectives(rules string, dataFiles map[string][]byte) bodyDirectives {
	effects := make(map[string]bodyEffect, len(dataFiles))
	inProgress := make(map[string]struct{})
	var walk func(name, text string) bodyEffect
	walk = func(name, text string) bodyEffect {
		var effect bodyEffect
		for line := range strings.SplitSeq(joinActiveRuleLines(text), "\n") {
			if match := requestBodyAccessPattern.FindStringSubmatch(line); match != nil {
				effect.access = bodyValue{strings.ToLower(strings.Trim(match[1], `"'`)), true}
				continue
			}
			if match := requestBodyLimitPattern.FindStringSubmatch(line); match != nil {
				effect.limit = bodyValue{strings.Trim(match[1], `"'`), true}
				continue
			}
			if match := inMemoryLimitPattern.FindStringSubmatch(line); match != nil {
				effect.inMemory = bodyValue{strings.Trim(match[1], `"'`), true}
				continue
			}
			// The same parser as forEachRuleText, so both walks visit the same files.
			target, ok := ruleDataIncludeName(line)
			if !ok {
				continue
			}
			child := path.Join(path.Dir(name), target)
			data, ok := dataFiles[child]
			if !ok {
				continue
			}
			// Coraza's recursion limit rejects an Include cycle at compile; the
			// walk only has to end, so a file already being walked adds nothing.
			if _, cycle := inProgress[child]; cycle {
				continue
			}
			childEffect, done := effects[child]
			if !done {
				inProgress[child] = struct{}{}
				childEffect = walk(child, string(data))
				delete(inProgress, child)
				effects[child] = childEffect
			}
			effect.overlay(childEffect)
		}
		return effect
	}
	effect := walk("", rules)
	final := bodyEffect{
		access:   bodyValue{"on", true},
		limit:    bodyValue{strconv.Itoa(MaxRequestBodyLimit), true},
		inMemory: bodyValue{"0", true},
	}
	final.overlay(effect)
	return bodyDirectives{
		access: final.access.value, limit: final.limit.value, inMemory: final.inMemory.value,
		limitSet: effect.limit.set, inMemorySet: effect.inMemory.set,
	}
}

// ValidateAssembledBodyLimits checks the effective request-body directives of an
// assembled RuleSet, following Include of RuleData files in the order Coraza
// compiles them (see effectiveBodyDirectives for the defaults). envoy-coraza
// refuses a policy that ends with body access on and a SecRequestBodyLimit
// outside (0, MaxRequestBodyLimit], so a policy without these directives is
// accepted. Per-source validation cannot see a directive supplied by another
// RuleSource, so this check runs on the assembled content.
func ValidateAssembledBodyLimits(rules string, dataFiles map[string][]byte) error {
	state := effectiveBodyDirectives(rules, dataFiles)
	limit, limitErr := strconv.ParseInt(state.limit, 10, 64)
	// Defence in depth for direct callers: ValidateIncludes already range-checks every visible SecRequestBodyLimit.
	if state.access == "on" && (limitErr != nil || limit <= 0 || limit > MaxRequestBodyLimit) {
		return fmt.Errorf("SecRequestBodyLimit %s is not within the envoy-coraza range of (0, %d] bytes", state.limit, MaxRequestBodyLimit)
	}
	return nil
}

// checkInMemoryLimit rejects an assembled RuleSet whose last
// SecRequestBodyInMemoryLimit differs from the effective SecRequestBodyLimit,
// whether or not body access is on. Coraza accepts a value at or below the
// limit, but envoy-coraza refuses a lower one, as the body would spill to a
// file, and Coraza rejects an explicit 0, so a set value must equal the limit.
// A RuleSet that never sets it is accepted.
func checkInMemoryLimit(rules string, dataFiles map[string][]byte) error {
	state := effectiveBodyDirectives(rules, dataFiles)
	if !state.inMemorySet {
		return nil
	}
	inMemory, inMemoryErr := strconv.ParseInt(state.inMemory, 10, 64)
	limit, limitErr := strconv.ParseInt(state.limit, 10, 64)
	if inMemoryErr == nil && limitErr == nil && inMemory > 0 && inMemory == limit {
		return nil
	}
	return fmt.Errorf("SecRequestBodyInMemoryLimit %s must equal the effective SecRequestBodyLimit of %s: envoy-coraza refuses any other value; set it to %s or remove it", state.inMemory, state.limit, state.limit)
}

// nonRuleCrsTarget reports whether target names a literal file in the embedded
// CRS tree whose extension is not .conf, after the path cleaning the plugin's
// filesystem applies. Coraza parses the target as SecLang: the .data files and
// the .conf.example templates compile zero rules or fail with "unknown
// directive", so the plugin either NACKs the push or enforces nothing while the
// Engine reports Ready (see isRuntimeResolvedPath). Unsupported globs are
// rejected by ValidateCorazaRSIncludes; the bare crs directory is matched too,
// since it is not a file.
func nonRuleCrsTarget(target string) bool {
	target = path.Clean(target)
	var rel string
	switch {
	case target == "crs":
		// The embedded directory itself, never a file.
		return true
	case strings.HasPrefix(target, "crs/"):
		rel = strings.TrimPrefix(target, "crs/")
	default:
		return false
	}
	return !isGlob(rel) && !strings.HasSuffix(rel, ".conf")
}

// allowedIncludeTargets lists the reference forms a tenant may use. It is
// static so neither a rejected path nor rule content can leak into status.
const allowedIncludeTargets = "crs/crs-setup.conf, crs/rules/*.conf, crs/rules/<file>.conf or a RuleData file name"

// ValidateIncludes applies the renderer's Include contract and rejects paths
// that address the operator filesystem or directives that write host files.
// It also scans included RuleData files, since Coraza parses them as rule text.
//
// dataFiles are the RuleData files merged for the RuleSet. An Include of a
// RuleData name is parsed as rule text, so the content of every included file
// is scanned too. @pmFromFile data is never parsed as SecLang and is not
// scanned: a blocklist that happens to contain the text of a forbidden
// directive is valid. Pass nil on the RuleSource path, which has no merged data.
func ValidateIncludes(rules string, dataFiles map[string][]byte) error {
	if err := ValidateCorazaRSIncludes(rules, dataFiles); err != nil {
		return err
	}

	queue := []struct{ name, text string }{{text: rules}}
	scanned := make(map[string]struct{}, len(dataFiles))
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		included, err := validateRuleText(current.text)
		if err != nil {
			if current.name == "" {
				return err
			}
			return fmt.Errorf("included RuleData file %s: %w", current.name, err)
		}
		for _, name := range included {
			// Coraza resolves a nested Include relative to the including
			// file's directory, so the guard must scan that same file.
			name = path.Join(path.Dir(current.name), name)
			if _, seen := scanned[name]; seen {
				continue
			}
			data, ok := dataFiles[name]
			if !ok {
				continue
			}
			scanned[name] = struct{}{}
			queue = append(queue, struct{ name, text string }{name: name, text: string(data)})
		}
	}
	return nil
}

// validateRuleText rejects the directives and Include targets a tenant rule
// text (or an included data file) may not use. It returns the RuleData file
// names the text Includes, so the caller can scan their content too.
// shortcut: the CRS glob is not expanded for scanning; only crs/rules/*.conf is
// accepted, and those files resolve inside the plugin's embedded tree.
func validateRuleText(rules string) ([]string, error) {
	// Coraza skips blank and comment lines before checking for a line
	// continuation, so a trailing "\" would swallow the first directive of
	// validationTrailer and report a confusing action error.
	lastContinued := false
	for line := range strings.SplitSeq(rules, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lastContinued = strings.HasSuffix(line, `\`)
		}
	}
	if lastContinued {
		return nil, errors.New(`rule text ends with a line continuation: remove the trailing "\"`)
	}

	var included []string
	for line := range strings.SplitSeq(joinActiveRuleLines(rules), "\n") {
		if match := forbiddenDirectivePattern.FindStringSubmatch(line); match != nil {
			return nil, fmt.Errorf("%s is not allowed: rule validation must not write host files", match[1])
		}
		if match := uploadKeepFilesPattern.FindStringSubmatch(line); match != nil {
			if len(match) < 2 || !strings.EqualFold(strings.Trim(match[1], `"'`), "off") {
				return nil, errors.New("SecUploadKeepFiles is not allowed: rule validation must not write host files")
			}
		}
		if auditLogPattern.MatchString(line) {
			return nil, errors.New("SecAuditLog is not supported by envoy-coraza: remove it")
		}
		if err := checkHostDirective(line); err != nil {
			return nil, err
		}
		match := includePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		target := includeTarget(match[1])
		// Coraza expands a glob from the untrimmed argument, so a padded glob
		// matches nothing and compiles a zero-rule WAF without an error. It
		// trims only the literal name it opens, so a padded non-glob resolves
		// normally.
		if strings.Contains(target, "*") {
			if target != strings.TrimSpace(target) {
				return nil, errors.New(`include of a glob must not be padded: Coraza expands the glob before trimming, so padding makes it match nothing; use ` + allowedIncludeTargets)
			}
		} else {
			target = strings.TrimSpace(target)
		}
		switch {
		case strings.ContainsAny(target, `"'`):
			return nil, errors.New(`include target must not contain quotes: only double quotes around the whole target are stripped, use ` + allowedIncludeTargets)
		case isOSPath(target):
			return nil, errors.New(`include with an absolute or parent-relative path is not allowed: use ` + allowedIncludeTargets)
		case nonRuleCrsTarget(target):
			return nil, errors.New(`include of a non-rule file from the embedded CRS tree is not allowed: use ` + allowedIncludeTargets)
		case isRuntimeResolvedPath(target):
			// Embedded coraza-rs CRS tree; not a RuleData name.
		default:
			included = append(included, path.Clean(target))
		}
	}
	return included, nil
}

// ValidateRuleSourceRules validates SecLang rule text via Coraza. dataFiles
// supplies in-memory files for Include and @pmFromFile resolution. nil means no
// files are provided: missing-file errors are skipped (RuleSource controller
// path). Pass a non-nil map (including an empty map) to require that missing
// files appear in the map. RuleSet aggregate validation remains authoritative
// for cross-source and full RuleData-backed rules.
func ValidateRuleSourceRules(rules, ruleSourceName string, dataFiles map[string][]byte) error {
	// The guard is cheap and applies to patch-only fragments too: they are
	// skipped by Coraza, not by the directive and Include rules.
	if err := ValidateIncludes(rules, dataFiles); err != nil {
		return fmt.Errorf("RuleSource %s doesn't contain valid rules: %w", ruleSourceName, err)
	}
	if err := CheckDirectiveSyntax(rules, dataFiles); err != nil {
		return fmt.Errorf("RuleSource %s doesn't contain valid rules: %w", ruleSourceName, err)
	}
	if IsPatchOnlyFragment(rules) {
		return nil
	}
	waf, err := coraza.NewWAF(BuildWAFConfig(rules, dataFiles))
	if err != nil {
		if ShouldSkipMissingFileError(err, dataFiles) {
			return nil
		}
		return fmt.Errorf("RuleSource %s doesn't contain valid rules: %w", ruleSourceName, SanitizeErrorMessage(err))
	}
	CloseWAF(waf)
	return nil
}
