package billingexpr

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"
	"github.com/tidwall/gjson"
)

// RunExpr compiles (with cache) and executes an expression string.
// The environment exposes:
//   - p, c             — prompt / completion tokens (auto-excluding separately-priced sub-categories)
//   - len              — total input context length for tier conditions (never reduced by sub-category exclusion)
//   - cr, cc, cc1h     — cache read / creation / creation-1h tokens
//   - tier(name, value) — trace callback that records which tier matched
//   - max, min, abs, ceil, floor — standard math helpers
//
// Returns the resulting float64 quota (before group ratio) and a TraceResult
// with side-channel info captured by tier() during execution.
func RunExpr(exprStr string, params TokenParams) (float64, TraceResult, error) {
	return RunExprWithRequest(exprStr, params, RequestInput{})
}

func RunExprWithRequest(exprStr string, params TokenParams, request RequestInput) (float64, TraceResult, error) {
	entry, err := compileEntryFromCacheByHash(exprStr, ExprHashString(exprStr))
	if err != nil {
		return 0, TraceResult{}, err
	}
	return runProgram(entry.prog, entry.requestRules, entry.usedVars, params, request)
}

// RunExprByHash is like RunExpr but accepts a pre-computed hash for the cache
// lookup, avoiding a redundant SHA-256 computation when the caller already
// holds BillingSnapshot.ExprHash.
func RunExprByHash(exprStr, hash string, params TokenParams) (float64, TraceResult, error) {
	return RunExprByHashWithRequest(exprStr, hash, params, RequestInput{})
}

func RunExprByHashWithRequest(exprStr, hash string, params TokenParams, request RequestInput) (float64, TraceResult, error) {
	entry, err := compileEntryFromCacheByHash(exprStr, hash)
	if err != nil {
		return 0, TraceResult{}, err
	}
	return runProgram(entry.prog, entry.requestRules, entry.usedVars, params, request)
}

func runProgram(prog *vm.Program, requestRules []RequestRuleTrace, usedVars map[string]bool, params TokenParams, request RequestInput) (float64, TraceResult, error) {
	trace := TraceResult{
		BillingUnit:  BillingUnitToken,
		RequestRules: append([]RequestRuleTrace(nil), requestRules...),
	}
	headers := normalizeHeaders(request.Headers)
	now := time.Now()
	if request.EvaluationTime != nil && !request.EvaluationTime.IsZero() {
		now = *request.EvaluationTime
	}
	if request.Frozen != nil {
		headers = request.Frozen.Headers
		if !request.Frozen.RequestedAt.IsZero() {
			now = request.Frozen.RequestedAt
		}
	}
	imageCount := 1
	if usedVars["image_count"] {
		if request.ImageCount != nil {
			imageCount = *request.ImageCount
		}
		if imageCount < 1 || imageCount > dto.MaxImageN {
			return 0, trace, fmt.Errorf("image_count must be between 1 and %d", dto.MaxImageN)
		}
		trace.ImageCount = &imageCount
	}

	env := map[string]any{
		"image_count": float64(imageCount),
		"p":           params.P,
		"c":           params.C,
		"len":         params.Len,
		"cr":          params.CR,
		"cc":          params.CC,
		"cc1h":        params.CC1h,
		"img":         params.Img,
		"img_cr":      params.ImgCR,
		"img_o":       params.ImgO,
		"ai":          params.AI,
		"ao":          params.AO,
		"tier": func(name string, value float64) float64 {
			trace.MatchedTier = name
			trace.Cost = value
			return value
		},
		"fixed": func(amount float64) float64 {
			trace.BillingUnit = BillingUnitRequest
			trace.FixedPrice = &amount
			return amount * 1_000_000
		},
		requestRuleTraceFunction: func(ruleIndex int, matched bool, multiplier float64) float64 {
			if matched && ruleIndex >= 0 && ruleIndex < len(trace.RequestRules) {
				trace.RequestRules[ruleIndex].Matched = true
			}
			if matched {
				return multiplier
			}
			return 1
		},
		requestRuleTraceIntFunction: func(ruleIndex int, matched bool, multiplier int) int {
			if matched && ruleIndex >= 0 && ruleIndex < len(trace.RequestRules) {
				trace.RequestRules[ruleIndex].Matched = true
			}
			if matched {
				return multiplier
			}
			return 1
		},
		"header": func(key string) string {
			return headers[strings.ToLower(strings.TrimSpace(key))]
		},
		"param": func(path string) any {
			path = strings.TrimSpace(path)
			if request.Frozen != nil {
				return request.Frozen.Params[path]
			}
			if path == "" || len(request.Body) == 0 {
				return nil
			}
			result := gjson.GetBytes(request.Body, path)
			if !result.Exists() {
				return nil
			}
			return result.Value()
		},
		"u": func(name string) any {
			if request.Usage == nil {
				return nil
			}
			return request.Usage[strings.TrimSpace(name)]
		},
		"has": func(source any, substr string) bool {
			if source == nil || substr == "" {
				return false
			}
			return strings.Contains(fmt.Sprint(source), substr)
		},
		"hour":    func(tz string) int { return timeInZone(tz, now).Hour() },
		"minute":  func(tz string) int { return timeInZone(tz, now).Minute() },
		"weekday": func(tz string) int { return int(timeInZone(tz, now).Weekday()) },
		"month":   func(tz string) int { return int(timeInZone(tz, now).Month()) },
		"day":     func(tz string) int { return timeInZone(tz, now).Day() },
		"max":     math.Max,
		"min":     math.Min,
		"abs":     math.Abs,
		"ceil":    math.Ceil,
		"floor":   math.Floor,
	}

	out, err := expr.Run(prog, env)
	if err != nil {
		return 0, trace, fmt.Errorf("expr run error: %w", err)
	}
	f, ok := out.(float64)
	if !ok {
		return 0, trace, fmt.Errorf("expr result is %T, want float64", out)
	}
	return f, trace, nil
}

func timeInZone(tz string, now time.Time) time.Time {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return now.UTC()
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return now.UTC()
	}
	return now.In(loc)
}

// ImagePricingNeedsOutputSize detects request probes that can read measured
// dimensions or a resolution derived from those dimensions. Unknown probes
// require a local artifact so delivery cannot change price selection.
func ImagePricingNeedsOutputSize(expression string, sizeKnown, resolutionKnown bool) bool {
	_, body := ParseExprVersion(expression)
	tree, err := parser.Parse(body)
	if err != nil {
		return true
	}
	var references, calls int
	requiresSize := ast.Find(tree.Node, func(node ast.Node) bool {
		if identifier, ok := node.(*ast.IdentifierNode); ok && identifier.Value == "param" {
			references++
		}
		call, ok := node.(*ast.CallNode)
		if !ok {
			return false
		}
		callee, ok := call.Callee.(*ast.IdentifierNode)
		if !ok || callee.Value != "param" {
			return false
		}
		calls++
		if len(call.Arguments) != 1 {
			return true
		}
		path, ok := call.Arguments[0].(*ast.StringNode)
		if !ok {
			return true
		}
		key, _, _ := strings.Cut(strings.TrimSpace(path.Value), ".")
		if strings.ContainsAny(key, "*?#|@[]{}\\!") {
			return true
		}
		switch key {
		case "actual_width", "actual_height", "output_pixels":
			return true
		case "size":
			return !sizeKnown
		case "resolution", "billing_resolution", "generationConfig", "extra_body":
			return !resolutionKnown
		}
		return false
	}) != nil
	// A reference outside a direct call can invoke the probe through an alias.
	return requiresSize || references != calls
}

// FreezeTaskRequestInput resolves every literal request probe before execution,
// including probes in branches that measured usage may enter only on completion.
// Dynamic probe names cannot be frozen safely without persisting the whole
// request, and authentication headers must never enter persisted billing state.
func FreezeTaskRequestInput(exprStr string, request RequestInput, requestedAt time.Time) (*RequestSnapshot, error) {
	_, body := ParseExprVersion(exprStr)
	tree, err := parser.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("task request pricing expression is invalid: %w", err)
	}
	if requestedAt.IsZero() {
		requestedAt = time.Now()
	}
	snapshot := &RequestSnapshot{RequestedAt: requestedAt, Headers: map[string]string{}, Params: map[string]any{}}
	headers := normalizeHeaders(request.Headers)
	var probeErr error
	ast.Find(tree.Node, func(node ast.Node) bool {
		call, ok := node.(*ast.CallNode)
		if !ok {
			return false
		}
		callee, ok := call.Callee.(*ast.IdentifierNode)
		if !ok || (callee.Value != "param" && callee.Value != "header") {
			return false
		}
		if len(call.Arguments) != 1 {
			probeErr = fmt.Errorf("task request pricing probes require one literal string argument")
			return true
		}
		literal, ok := call.Arguments[0].(*ast.StringNode)
		if !ok {
			probeErr = fmt.Errorf("task request pricing probes require literal string arguments")
			return true
		}
		key := strings.TrimSpace(literal.Value)
		if callee.Value == "header" {
			key = strings.ToLower(key)
			switch key {
			case "authorization", "proxy-authorization", "cookie", "set-cookie", "api-key", "x-api-key", "x-goog-api-key", "x-auth-token":
				probeErr = fmt.Errorf("task request pricing must not reference authentication headers")
				return true
			}
			snapshot.Headers[key] = headers[key]
			return false
		}
		if key != "" {
			result := gjson.GetBytes(request.Body, key)
			if result.Exists() {
				snapshot.Params[key] = result.Value()
			}
		}
		return false
	})
	if probeErr != nil {
		return nil, probeErr
	}
	return snapshot, nil
}

func normalizeHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return map[string]string{}
	}
	normalized := make(map[string]string, len(headers))
	for key, value := range headers {
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(value)
		if k == "" || v == "" {
			continue
		}
		normalized[k] = v
	}
	return normalized
}
