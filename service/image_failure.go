package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
)

const (
	asyncImageProviderErrorBodyLimit = 64 << 10
	asyncImageProviderMessageLimit   = common.LocalLogContentLimit
	asyncImageProviderCodeLimit      = 128
	asyncImageProviderRequestIDLimit = 191
)

var (
	asyncImageBearerCredentialPattern    = regexp.MustCompile(`(?i)(\bbearer\s+)[^\s,;"']+`)
	asyncImageNamedCredentialPattern     = regexp.MustCompile(`(?i)(\b(?:api[_ -]?key|authorization|access[_ -]?token|secret|password)\b(?:\s+(?:provided|supplied))?["']?\s*[:=]\s*["']?)[^\s,;"'}]+`)
	asyncImageGoogleAPIKeyPattern        = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`)
	asyncImageOpenAIAPIKeyPattern        = regexp.MustCompile(`\bsk[-_][0-9A-Za-z_-]+`)
	imageReferenceSizeRejectionPattern   = regexp.MustCompile(`(?i)^reference image exceeds limit:\s*[0-9]{1,12}(?:\.[0-9]{1,6})?\s*(?:GB|MB|KB|B)\s+limit exceeded\.?$`)
	imageReferenceDownloadTimeoutPattern = regexp.MustCompile(`(?i)^error while downloading https?://\S+\s+(?:get|head)\s+"https?://[^"\s]+(?:"\s*:)?\s+dial tcp [^\r\n]+: i/o timeout(?:\s+(?:400|invalid_argument)){0,2}$`)
	imageExplicitReferenceFetchPattern   = regexp.MustCompile(`(?i)^(?:(?:provider api|proxy) error:\s*)?(?:(?:image_url fetch|image reference (?:download|fetch)|reference image (?:download|fetch)|reference material (?:download|fetch)|reference media (?:download|fetch)|reference dns|fetch image|cannot fetch image)\b.*(?:failed|failure|timeout|timed out|deadline exceeded|exceeded|unreachable|refused|connection reset)|reference media could not be downloaded\b|error while downloading https?://|参考图(?:\s*#?\d+)?\s*(?:拉取(?:失败|超时)|链接无法访问|国内下载中转失败)|参考素材(?:下载|拉取)(?:失败|超时)|参考素材(?:链接无法访问|域名解析失败)|无法下载参考图|国内下载中转失败)`)
	imageQuotaUnavailablePattern         = regexp.MustCompile(`\b(?:quotas?|balances?|credits?|capacity)(?:\s+(?:is|are|was|were|currently|temporarily|now|has|been|completely|fully|already|remaining|available)){0,4}\s+(?:unavailable|exhausted|insufficient|depleted|exceeded|empty|not\s+available)\b|` +
		`\b(?:insufficient|exhausted|unavailable|depleted|no(?:\s+available|\s+remaining)?|not\s+enough|out\s+of|(?:run|ran)\s+out\s+of)\s+(?:(?:upstream|provider|account|image|generation|available|remaining)\s+){0,3}(?:quotas?|balances?|credits?|capacity)\b|` +
		`(?:额度|配额|余额|积分|点数|容量)(?:已经|已被|当前|目前|暂时|可用|剩余|全部|基本|均|已|暂){0,3}(?:不足|不够|耗尽|用尽|用完|不可用)|(?:没有|暂无|无)(?:足够的?|可用的?|剩余的?)?(?:上游|供应商|账户)?(?:额度|配额|余额|积分|点数|容量)`)
	imageQuotaNegationPattern                 = regexp.MustCompile(`\b(?:if|unless)\b|\b(?:not|never|no longer)\s+(?:currently\s+|temporarily\s+|fully\s+|been\s+)?(?:unavailable|exhausted|insufficient|depleted|exceeded)\b|(?:并非|并不|不是|未出现|未发生|如果|假如|若)(?:由于|因为)?(?:额度|配额|余额|积分|点数|容量)`)
	imageSubmissionURLPattern                 = regexp.MustCompile(`(?i)\bhttps?://[^\s\p{Han}<>"'(),;，。；！？、（）【】《》]+`)
	imageSubmissionTracePattern               = regexp.MustCompile(`(?i)(?:\b(?:request|trace|span|correlation)[ _-]?id|请求\s*id)\s*[:=：]\s*[^\s\p{Han}<>"'(),;，。；！？、（）【】《》]+`)
	imageCapacitySubjectPattern               = regexp.MustCompile(`并发|槽位|账户池|账号池|资源池|资源(?:已经|当前|可用|剩余|全部|已|暂时){0,3}(?:耗尽|用尽|不足|不可用)|\b(?:concurrency|concurrent|capacity|slots?|account[ _-]+pools?|resource[ _-]+pools?)\b|\bresources?(?:[ _-]+(?:is|are|has|have|been|currently|completely)){0,4}[ _-]+(?:exhausted|unavailable)\b`)
	imageCapacityFailurePattern               = regexp.MustCompile(`已满|满载|耗尽|用尽|不足|不可用|超时|\b(?:full|saturated|exhausted|unavailable|timeout|timed[ _-]+out|no[ _-]+available|none[ _-]+available)\b`)
	imageRequestProcessingFailurePattern      = regexp.MustCompile(`(?:请求|操作)(?:处理|执行)(?:失败|出错)|\b(?:request[ _-]+processing[ _-]+(?:failed|failure)|(?:failed|unable|could[ _-]+not)[ _-]+to[ _-]+process[ _-]+(?:the[ _-]+)?request|could[ _-]+not[ _-]+process[ _-]+(?:the[ _-]+)?request)\b`)
	imageSubmissionNegationPattern            = regexp.MustCompile(`\b(?:if|unless)\b|\b(?:not|never|no[ _-]+longer)[ _-]+(?:(?:currently|temporarily|fully|been|ever|yet)[ _-]+){0,3}(?:full|exhausted|unavailable|saturated|failed|failing)\b|\bno[ _-]+request[ _-]+processing[ _-]+failure\b|并非|并不|不是|未出现|未发生|没有发生|没有(?:请求|操作)(?:处理|执行)(?:失败|出错)|如果|假如|若`)
	imageReferenceTransportSubjectPattern     = regexp.MustCompile(`\b(?:file\s*data|file\s*uri|remote(?:\s+(?:file|image|reference))?\s*(?:uri|url)s?)\b|远程\s*(?:图片|图像|参考图|文件)?\s*(?:链接|地址|uri|url)|文件数据`)
	imageReferenceTransportTargetPattern      = regexp.MustCompile(`\byoutube\b|\b(?:gateway\s+)?file\s*ids?\b|网关(?:上传)?文件\s*(?:id|标识)`)
	imageReferenceTransportRequirementPattern = regexp.MustCompile(`\b(?:requires?|required|needs?|(?:must|has\s+to|have\s+to)\s+(?:use|provide|be)|(?:only|exclusively)\s+(?:accepts?|supports?|allows?)|(?:accepts?|supports?|allows?)\s+(?:only|exclusively)|(?:limited|restricted)\s+to)\b|\bonly\b.{0,100}\b(?:supported|accepted|allowed)\b|(?:仅|只)(?:能)?(?:支持|接受|允许|使用)|(?:需要|要求|必须)(?:使用|提供)?|仅限|只限|限定为|限于|限制为`)
	imageReferenceHTTPURLPattern              = regexp.MustCompile(`\bhttps?(?:\s*\(s\))?\b|\b(?:public|external|arbitrary|ordinary)\s+(?:(?:image|reference)\s+)?urls?\b|(?:公网|外部|普通|任意)(?:图片|图像|参考图)?(?:链接|地址|url)`)
	imageReferenceTransportRejectionPattern   = regexp.MustCompile(`\b(?:does\s+not|doesn't|cannot|can't|will\s+not|won't)\s+(?:accept|support|use|handle)\b|\bnot\s+(?:supported|allowed|accepted)\b|\b(?:unsupported|rejected|rejects?|disallowed)\b|不支持|不接受|无法(?:支持|接受|使用)|禁止`)
	imageReferenceTransportNegationPattern    = regexp.MustCompile(`\b(?:if|unless|examples?|sample|hypothetical|moderation|censor(?:ed|ship)?|copyright|policy)\b|\b(?:not|no\s+longer)\s+(?:only|required|unsupported|rejected|limited|restricted)\b|\b(?:does\s+not|doesn't)\s+require\b|\b(?:actually|now)\s+supports?\b|\b(?:prompt|input)\s+(?:contains?|says?)\b|\bquoted\s+(?:error|text|message)\b|并非|不是|不再要求|无需|不要求|已经支持|已支持|如果|假如|示例|例如|引用|提示词包含|审核|违规|不合规|安全|鉴权|认证|授权|无权限|密钥`)
	imageReferenceInputRejectionPattern       = regexp.MustCompile(`\b(?:invalid|unsupported|missing|malformed|incompatible|corrupt(?:ed)?|damaged|empty|undecodable|too\s+(?:many|large|long))\s+(?:(?:the|input|image|reference)\s+){0,3}(?:prompt|parameters?|dimensions?|resolution|size|format|mime(?:\s+type)?|mask|file\s*id|image\s+data)\b|` +
		`\b(?:requires?|needs?)\s+(?:(?:a|the|valid|specific|correct|input)\s+){0,3}(?:prompt|parameters?|dimensions?|resolution|size|format|mime(?:\s+type)?|mask)\b|` +
		`\b(?:prompt|parameters?|dimensions?|resolution|size|format|mime(?:\s+type)?|mask|image\s+count|image\s+data)\b.{0,60}\b(?:invalid|unsupported|not\s+supported|missing|required|exceeds?|exceeded|corrupt(?:ed)?|damaged|too\s+(?:many|large|long))\b|` +
		`\bfile\s*id\b.{0,30}\b(?:invalid|malformed|expired|not\s+found)\b|\b(?:missing|empty|no)\s+(?:(?:reference|input)\s+)?images?\b|\b(?:invalid|malformed|corrupt(?:ed)?|damaged)\s+(?:(?:reference|input)\s+)?images?\b|` +
		`\b(?:decode|decoding|parse|parsing)\s+(?:failed|failure|error)\b|\b(?:cannot|could\s+not|unable\s+to)\s+(?:decode|parse)\b|` +
		`(?:提示词|参数|尺寸|分辨率|格式|掩码|图片数量|参考图数量|图像数据|文件标识).{0,12}(?:错误|无效|不支持|超限|过大|过多|缺失|损坏)|(?:解码|解析)(?:失败|错误)|缺少(?:参考图|输入图片)|未提供(?:参考图|输入图片)`)
)

type AsyncImageFailure struct {
	Code                         int
	InternalCode                 string
	Message                      string
	HTTPStatus                   int
	ProviderCode                 string
	ProviderStatus               string
	UpstreamRequestID            string
	RetryAfter                   time.Duration
	ExecutionUnknown             bool
	UpstreamTerminal             bool `json:"-"`
	RetrySameChannel             bool `json:"-"`
	RetryableHTTPResponse        bool `json:"-"`
	SynchronousRetryableResponse bool `json:"-"`
	SubmissionRejected           bool `json:"-"`
	ReferenceRejectionVerified   bool `json:"-"`
	ReferenceTransportFallback   bool
}

type AsyncImagePending struct {
	TaskId     string
	RetryAfter time.Duration
}

func (pending *AsyncImagePending) Error() string { return "upstream image job is pending" }

func (failure *AsyncImageFailure) Error() string { return failure.Message }

func NewImageReferenceFailure(index int, err error) *AsyncImageFailure {
	diagnostic := SanitizeAsyncImageDiagnostic(err.Error(), asyncImageProviderMessageLimit)
	message := fmt.Sprintf("Reference image %d: %s", max(1, index), diagnostic)
	var existing *AsyncImageFailure
	if errors.As(err, &existing) {
		failure := *existing
		failure.Message = message
		return &failure
	}
	if IsImageValidationError(err) {
		return &AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: message}
	}
	return &AsyncImageFailure{Code: 602, InternalCode: "reference_download_failed", Message: message}
}

func IsImageReferenceDownloadTimeout(failure *AsyncImageFailure) bool {
	if failure == nil || failure.Code != 602 {
		return false
	}
	message := strings.ToLower(failure.Message)
	return strings.Contains(message, "timeout") || strings.Contains(message, "timed out") || strings.Contains(message, "deadline exceeded") || strings.Contains(message, "exceeded its total time budget") || strings.Contains(message, "超时")
}

func ImageRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32); err == nil {
		return time.Duration(max(0, min(seconds, 86400))) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil {
		return min(24*time.Hour, max(0, deadline.Sub(now)))
	}
	return 0
}

// SanitizeAsyncImageDiagnostic bounds diagnostic text and masks credentials and URLs.
func SanitizeAsyncImageDiagnostic(value string, limit int) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") || strings.HasPrefix(value, "[") {
		var decoded any
		if common.UnmarshalJsonStr(value, &decoded) != nil {
			return ""
		}
		value = asyncImageErrorMessage(decoded, 0)
	}
	return SanitizeAsyncImageText(value, limit)
}

// SanitizeAsyncImageText preserves explicitly permitted user text, including
// JSON-shaped prompts, while bounding it and masking credentials and URLs.
func SanitizeAsyncImageText(value string, limit int) string {
	value = strings.TrimSpace(common.MaskSensitiveInfo(value))
	value = asyncImageBearerCredentialPattern.ReplaceAllString(value, "${1}***")
	value = asyncImageNamedCredentialPattern.ReplaceAllString(value, "${1}***")
	value = asyncImageGoogleAPIKeyPattern.ReplaceAllString(value, "***")
	value = asyncImageOpenAIAPIKeyPattern.ReplaceAllString(value, "***")
	return limitAsyncImageProviderDiagnostic(value, limit)
}

// SanitizeAsyncImageAttempt also protects legacy attempts read from storage;
// newly persisted diagnostics already pass through the same field limits.
func SanitizeAsyncImageAttempt(attempt ImageChannelAttempt) ImageChannelAttempt {
	attempt.ErrorMessage = SanitizeAsyncImageDiagnostic(attempt.ErrorMessage, asyncImageProviderMessageLimit)
	attempt.ProviderCode = SanitizeAsyncImageDiagnostic(attempt.ProviderCode, asyncImageProviderCodeLimit)
	attempt.ProviderStatus = SanitizeAsyncImageDiagnostic(attempt.ProviderStatus, asyncImageProviderCodeLimit)
	attempt.UpstreamRequestID = SanitizeAsyncImageDiagnostic(attempt.UpstreamRequestID, asyncImageProviderRequestIDLimit)
	for i := range attempt.LocalReferenceAttempts {
		attempt.LocalReferenceAttempts[i].ErrorMessage = SanitizeAsyncImageDiagnostic(attempt.LocalReferenceAttempts[i].ErrorMessage, asyncImageProviderMessageLimit)
	}
	return attempt
}

// asyncImageErrorMessage only reads diagnostic fields, never echoed request
// input, prompts, credentials or a serialized copy of the response object.
func asyncImageErrorMessage(value any, depth int) string {
	if depth >= 6 {
		return ""
	}
	switch typed := value.(type) {
	case string:
		message := strings.TrimSpace(typed)
		if strings.HasPrefix(message, "{") || strings.HasPrefix(message, "[") {
			var decoded any
			if common.UnmarshalJsonStr(message, &decoded) != nil {
				return ""
			}
			return asyncImageErrorMessage(decoded, depth+1)
		}
		return message
	case map[string]any:
		for _, key := range []string{"error", "detail", "message", "msg", "reason"} {
			if message := asyncImageErrorMessage(typed[key], depth+1); message != "" {
				if location, ok := typed["loc"].([]any); ok {
					var path strings.Builder
					for _, part := range location {
						switch part.(type) {
						case string, float64:
							path.WriteByte('/')
							path.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(fmt.Sprint(part)))
						}
					}
					if path.Len() > 0 {
						return path.String() + ": " + message
					}
				}
				return message
			}
		}
	case []any:
		messages := make([]string, 0, min(len(typed), 20))
		for _, item := range typed[:min(len(typed), 20)] {
			if message := asyncImageErrorMessage(item, depth+1); message != "" {
				messages = append(messages, message)
			}
		}
		return strings.Join(messages, "; ")
	}
	return ""
}

// AsyncImageTransportFailure preserves the dispatch barrier while separating
// timeout, connection loss and accepted-response parsing diagnostics.
func AsyncImageTransportFailure(err error, task model.AsyncImageTask, responseInvalid bool, headers http.Header) *AsyncImageFailure {
	code, internal, message := 608, "upstream_transport_disconnected", "Upstream connection was interrupted after dispatch; execution could not be confirmed"
	var networkError net.Error
	switch {
	case responseInvalid:
		internal, message = "upstream_response_invalid", "Upstream response could not be read or parsed after dispatch; execution could not be confirmed"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout():
		internal, message = "upstream_transport_timeout", "Upstream request timed out after dispatch; execution could not be confirmed"
	case errors.Is(err, context.Canceled):
		internal, message = "upstream_transport_canceled", "Upstream request was interrupted after dispatch; execution could not be confirmed"
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		message += " (unexpected EOF)"
	case errors.Is(err, io.EOF):
		message += " (EOF)"
	}
	unknown := task.UpstreamTaskId == ""
	if !unknown {
		code = 606
		message += "; only the existing upstream job may be polled again"
	}
	return &AsyncImageFailure{Code: code, InternalCode: internal, Message: message, ExecutionUnknown: unknown, UpstreamRequestID: AsyncImageResponseRequestID(headers)}
}

// AsyncImageResponseRequestID accepts provider response headers only. Local
// correlation IDs and request payload fields are not inferred as provider IDs.
func AsyncImageResponseRequestID(headers http.Header) string {
	for _, key := range []string{"X-Goog-Request-Id", common.UpstreamRequestIdKey, common.RequestIdKey, "X-Request-Id", "Request-Id"} {
		if requestID := headers.Get(key); requestID != "" {
			return SanitizeAsyncImageDiagnostic(requestID, asyncImageProviderRequestIDLimit)
		}
	}
	return ""
}

func limitAsyncImageProviderDiagnostic(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) > limit {
		value = string(runes[:limit])
	}
	return value
}

func findAsyncImageProviderRequestID(value any, depth int) string {
	if depth >= 6 {
		return ""
	}
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", ""), "_", ""))
			if normalized != "requestid" && normalized != "xrequestid" && normalized != "xgoogrequestid" {
				continue
			}
			if requestID, ok := child.(string); ok && strings.TrimSpace(requestID) != "" {
				return requestID
			}
		}
		for _, key := range []string{"error", "detail", "details"} {
			if requestID := findAsyncImageProviderRequestID(typed[key], depth+1); requestID != "" {
				return requestID
			}
		}
	case []any:
		for _, child := range typed[:min(len(typed), 20)] {
			if requestID := findAsyncImageProviderRequestID(child, depth+1); requestID != "" {
				return requestID
			}
		}
	}
	return ""
}

// ClassifyGeminiAsyncImageHTTPFailure reads the provider response before the
// compatibility error layer can replace its diagnostic message. Only bounded,
// sanitized fields are retained on the durable image attempt.
func ClassifyGeminiAsyncImageHTTPFailure(ctx context.Context, response *http.Response) *AsyncImageFailure {
	return classifyAsyncImageHTTPFailure(ctx, response, "", true)
}

// ClassifyOpenAIAsyncImageHTTPFailure preserves provider diagnostics while
// retaining channel status mappings for retry classification. HTTPStatus is
// always the actual response status, rather than the mapped status.
func ClassifyOpenAIAsyncImageHTTPFailure(ctx context.Context, response *http.Response, statusCodeMapping string) *AsyncImageFailure {
	return classifyAsyncImageHTTPFailure(ctx, response, statusCodeMapping, false)
}

func isImageRouteCompatibilityRejection(status int, providerCode, message string) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(providerCode), "image_size_not_supported") && !strings.Contains(strings.ToLower(message), "no eligible upstream image provider supports the requested image size or resolution tier") {
		return false
	}
	// A policy rejection must retain its terminal semantics even if the
	// upstream response also mentions an unavailable size or route.
	return ClassifyAsyncImageFailure(errors.New(providerCode+" "+message), status).Code != 601
}

// imageAccountCompatibilityCode only permits a new account after an explicit
// input rejection. Authentication, policy and ambiguous server failures keep
// their existing execution and retry semantics.
func imageAccountCompatibilityCode(status int, providerCode, message string) string {
	if isImageRouteCompatibilityRejection(status, providerCode, message) {
		return "upstream_image_route_incompatible"
	}
	if status == http.StatusBadRequest && isGenericImageInputRejectionCode(providerCode) && (imageReferenceTransportConstraint(message) != "" || imageReferenceSizeRejectionPattern.MatchString(strings.TrimSpace(message))) {
		return "upstream_image_reference_incompatible"
	}
	return ""
}

// imageReferenceTransportConstraint identifies a transport capability refusal,
// rather than a missing image, malformed input, or a quoted validation example.
// URLs and correlation IDs are opaque and cannot supply the matching words.
func imageReferenceTransportConstraint(message string) string {
	message = imageSubmissionURLPattern.ReplaceAllString(message, " [url] ")
	message = imageSubmissionTracePattern.ReplaceAllString(message, " [trace] ")
	message = strings.ToLower(strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(message)), " "))
	if imageReferenceTransportNegationPattern.MatchString(message) || imageReferenceInputRejectionPattern.MatchString(message) || !isImageReferenceRejectionEnvelope(message, 0, false) {
		return ""
	}
	constraint := ""
	for clause := range strings.FieldsFuncSeq(message, func(character rune) bool { return strings.ContainsRune(".!?;,\n\r。！？；，", character) }) {
		if imageReferenceTransportSubjectPattern.MatchString(clause) {
			if imageReferenceTransportTargetPattern.MatchString(clause) && imageReferenceTransportRequirementPattern.MatchString(clause) || imageReferenceHTTPURLPattern.MatchString(clause) && imageReferenceTransportRejectionPattern.MatchString(clause) {
				return "file_data"
			}
		}
		// The legacy YouTube-only refusal can recover by sending local image
		// data. A fileData-specific contract instead needs another channel.
		if strings.Contains(clause, "youtube") && imageReferenceTransportRequirementPattern.MatchString(clause) && (strings.Contains(clause, "only") || strings.Contains(clause, "仅") || strings.Contains(clause, "只")) && (strings.Contains(clause, "url") || strings.Contains(clause, "reference") || strings.Contains(clause, "link") || strings.Contains(clause, "链接") || strings.Contains(clause, "地址")) {
			constraint = "youtube_url"
		}
	}
	return constraint
}

func isGenericImageInputRejectionCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "", "400", "invalid_argument", "invalid_request", "invalid_request_error":
		return true
	}
	return false
}

// isImageReferenceRejectionEnvelope rejects contradictory execution evidence,
// including nested receipts, without restricting harmless provider metadata.
func isImageReferenceRejectionEnvelope(value any, depth int, transportConstraint bool) bool {
	if depth > 12 {
		return false
	}
	switch value := value.(type) {
	case map[string]any:
		for field, child := range value {
			name := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(field, "_", ""), "-", ""))
			switch name {
			case "requestid", "traceid", "spanid", "correlationid":
				if _, ok := child.(string); child != nil && !ok {
					return false
				}
				continue
			case "success", "issuccess", "accepted", "submitted", "succeeded", "completed":
				if child != nil && child != false {
					return false
				}
				continue
			case "status", "state", "code", "statuscode", "httpstatus", "httpstatuscode", "upstreamstatus", "upstreamstatuscode", "errorcode", "errorstatus", "responsestatus", "responsestatuscode":
				if child == nil || child == float64(http.StatusBadRequest) {
					continue
				}
				text, ok := child.(string)
				if !ok {
					return false
				}
				switch strings.ToLower(text) {
				case "", "error", "failed", "failure", "rejected", "400", "invalid_argument", "invalid_request", "invalid_request_error", "image_fetch_failed":
					continue
				default:
					return false
				}
			}
			executionEvidence := slices.Contains([]string{"id", "data", "generationid", "operationid", "predictionid", "executionid", "runid", "choices", "content", "artifacts", "receipt"}, name)
			if executionEvidence || strings.Contains(name, "task") || strings.Contains(name, "job") || strings.Contains(name, "result") || strings.Contains(name, "output") || strings.Contains(name, "receipt") || strings.Contains(name, "accepted") || strings.Contains(name, "submitted") || strings.Contains(name, "queued") || strings.Contains(name, "started") || strings.Contains(name, "completed") || strings.Contains(name, "succeeded") || strings.Contains(name, "b64") || strings.Contains(name, "base64") || strings.HasSuffix(name, "url") || strings.HasSuffix(name, "urls") || slices.Contains([]string{"image", "images"}, name) {
				switch child := child.(type) {
				case nil:
				case string:
					if strings.TrimSpace(child) != "" {
						return false
					}
				case []any:
					if len(child) > 0 {
						return false
					}
				case map[string]any:
					if len(child) > 0 {
						return false
					}
				default:
					return false
				}
				continue
			}
			if !isImageReferenceRejectionEnvelope(child, depth+1, transportConstraint) {
				return false
			}
		}
	case []any:
		for _, child := range value {
			if !isImageReferenceRejectionEnvelope(child, depth+1, transportConstraint) {
				return false
			}
		}
	case string:
		if transportConstraint {
			diagnostic := imageSubmissionURLPattern.ReplaceAllString(value, " [url] ")
			diagnostic = imageSubmissionTracePattern.ReplaceAllString(diagnostic, " [trace] ")
			diagnostic = strings.ToLower(strings.NewReplacer("_", " ", "-", " ").Replace(diagnostic))
			if imageReferenceTransportNegationPattern.MatchString(diagnostic) || imageReferenceInputRejectionPattern.MatchString(diagnostic) {
				return false
			}
			value = diagnostic
		}
		if ClassifyAsyncImageFailure(errors.New(value), http.StatusBadRequest).Code == 601 {
			return false
		}
		lowered := strings.ToLower(value)
		for _, signal := range []string{"unauthorized", "unauthenticated", "authentication", "authorization", "permission", "forbidden", "invalid_api_key", "submission_unknown", "execution_unknown", "submission status unknown", "execution status unknown", "result unknown", "possibly accepted", "may have been accepted", "could not confirm", "已受理", "已接收", "已提交", "提交成功", "正在处理", "处理中", "排队成功", "已排队", "已入队", "队列中", "执行中", "运行中", "生成中", "已生成", "生成成功", "已完成", "受理状态未知", "执行状态未知", "结果未知", "可能受理", "可能已受理"} {
			if strings.Contains(lowered, signal) {
				return false
			}
		}
		for word := range strings.FieldsFuncSeq(lowered, func(character rune) bool { return character < 'a' || character > 'z' }) {
			if slices.Contains([]string{"accepted", "pending", "queued", "running", "processing", "generating", "success", "succeeded", "completed", "submitted"}, word) {
				return false
			}
		}
	case nil, bool, float64:
	default:
		return false
	}
	return true
}

func isUndiagnosedImageSubmissionResponse(body []byte) bool {
	if strings.TrimSpace(string(body)) == "" {
		return true
	}
	var fields map[string]any
	if common.Unmarshal(body, &fields) != nil || fields == nil {
		return false
	}
	scopes := []map[string]any{fields}
	switch providerError := fields["error"].(type) {
	case nil:
	case string:
		if strings.TrimSpace(providerError) != "" {
			return false
		}
	case map[string]any:
		scopes = append(scopes, providerError)
	default:
		return false
	}
	for index, scope := range scopes {
		for field, value := range scope {
			switch field {
			case "error":
				if index != 0 {
					return false
				}
			case "code", "type", "status":
				if value == nil {
					continue
				}
				if _, numeric := value.(float64); numeric && field != "code" {
					return false
				}
				if !isGenericImageInputRejectionCode(fmt.Sprint(value)) {
					return false
				}
			case "message", "msg", "detail", "reason":
				if value != nil && value != "" {
					return false
				}
			case "request_id", "requestId", "requestID":
				if _, ok := value.(string); value != nil && !ok {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// isImageQuotaUnavailable recognizes an error category or diagnostic, rather
// than one provider's wording. The response envelope must still prove rejection.
func isImageQuotaUnavailable(value string) bool {
	if !isImageGatewayFailureDiagnostic(value, true) {
		return false
	}
	lowered := strings.ToLower(strings.NewReplacer("_", " ", "-", " ").Replace(value))
	for clause := range strings.FieldsFuncSeq(lowered, func(character rune) bool { return strings.ContainsRune(".!?;,\n\r。！？；，", character) }) {
		// Negated and conditional advice does not state that quota rejected
		// this operation. Keep the subject and failure in the same clause.
		if imageQuotaNegationPattern.MatchString(clause) {
			continue
		}
		if imageQuotaUnavailablePattern.MatchString(clause) {
			return true
		}
	}
	return false
}

// isRetryableImageGatewayResponse recognizes complete gateway rejections.
// The relay separately enforces its execution-protocol and known-job barriers.
func isRetryableImageGatewayResponse(failure *AsyncImageFailure, decoded any) bool {
	if failure == nil || failure.InternalCode != "upstream_failed" {
		return false
	}
	envelope, ok := decoded.(map[string]any)
	if !ok {
		return false
	}
	providerError, ok := envelope["error"].(map[string]any)
	if !ok {
		return false
	}
	providerCode, codeIsString := providerError["code"].(string)
	if providerError["code"] != nil && !codeIsString {
		if providerError["code"] != float64(failure.HTTPStatus) {
			return false
		}
		providerCode = strconv.Itoa(failure.HTTPStatus)
	}
	if providerCode == "" {
		providerCode, _ = providerError["type"].(string)
	}
	providerCode = strings.ToLower(strings.TrimSpace(providerCode))
	switch failure.HTTPStatus {
	case http.StatusBadGateway:
		if failure.Code != 606 {
			return false
		}
		if providerCode != "upstream_request_failed" {
			message, _ := providerError["message"].(string)
			if providerCode != "bad_response_body" || !strings.EqualFold(strings.TrimSpace(message), "service timeout, please try again later.") {
				return false
			}
			// Only this exact diagnostic is exempt from the general timeout
			// barrier. Inspect every other field of the complete response.
			checkedError := maps.Clone(providerError)
			checkedError["message"] = ""
			envelope = maps.Clone(envelope)
			envelope["error"] = checkedError
		}
	case http.StatusServiceUnavailable:
		if failure.Code != 603 && failure.Code != 606 && failure.Code != 610 || !isImageQuotaUnavailable(providerCode) && !isImageQuotaUnavailable(asyncImageErrorMessage(providerError, 0)) {
			return false
		}
	default:
		return false
	}
	// Unknown metadata fields are permitted. Recursively inspect their values
	// for receipts, outputs and contradictory failures instead of a field list.
	return isImageGatewayFailureMetadata(envelope, failure.HTTPStatus, providerCode, 0)
}

// A task-creation refusal is distinct from a failed request whose acceptance
// cannot be determined. Only the complete rejection envelope can authorize it.
func isImageTaskCreationRejection(failure *AsyncImageFailure, decoded any) bool {
	if failure == nil || failure.Code != 606 || failure.HTTPStatus != http.StatusInternalServerError || failure.Message != "上游创建任务失败，状态码:502" {
		return false
	}
	switch failure.ProviderCode {
	case "", "500", "internal_server_error", "upstream_error", "new_api_error", "one_api_error":
	default:
		return false
	}
	if _, object := decoded.(map[string]any); !object {
		return false
	}
	return isImageGatewayFailureMetadata(decoded, http.StatusInternalServerError, failure.ProviderCode, 0)
}

// imageSubmissionRejection distinguishes a recognized refusal from an unsafe
// envelope with the same diagnostic. A failed validation must not fall back to
// generic capacity-text retries.
func imageSubmissionRejection(decoded any) (int, bool) {
	envelope, ok := decoded.(map[string]any)
	if !ok {
		return 0, false
	}
	providerError, ok := envelope["error"].(map[string]any)
	if !ok {
		return 0, false
	}
	message, ok := providerError["message"].(string)
	if !ok {
		return 0, false
	}
	for _, pattern := range []*regexp.Regexp{imageSubmissionURLPattern, imageSubmissionTracePattern} {
		message = pattern.ReplaceAllStringFunc(message, func(value string) string {
			trimmed := strings.TrimRight(value, ".!?")
			return " [opaque]" + value[len(trimmed):]
		})
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(message)), " "))
	candidate, category := 0, 0
	providerCode, _ := providerError["code"].(string)
	temporaryServiceRefusal := normalized == "service error, please try again later." && strings.EqualFold(strings.TrimSpace(providerCode), "invalid_request")
	if temporaryServiceRefusal {
		// This supplier uses a generic input code for a transient refusal.
		// The complete envelope still has to prove that no job was accepted.
		candidate, category = 606, 606
	}
	for clause := range strings.FieldsFuncSeq(normalized, func(character rune) bool { return strings.ContainsRune(".!?;,\n\r。！？；，", character) }) {
		code := 0
		if imageCapacitySubjectPattern.MatchString(clause) && imageCapacityFailurePattern.MatchString(clause) {
			code = 603
		} else if imageRequestProcessingFailurePattern.MatchString(clause) {
			code = 606
		}
		if code != 0 {
			candidate = code
			if !imageSubmissionNegationPattern.MatchString(clause) && (category == 0 || code == 603) {
				category = code
			}
		}
	}
	if category == 0 {
		return candidate, false
	}
	// Only the rejected request-processing phrase may contain "processing".
	// Other accepted/unknown execution diagnostics must remain authoritative.
	diagnostic := imageRequestProcessingFailurePattern.ReplaceAllString(normalized, "request failure")
	rawDiagnostic := imageRequestProcessingFailurePattern.ReplaceAllString(strings.ToLower(message), "request failure")
	if !isImageGatewayFailureDiagnostic(diagnostic, true) || !isImageGatewayFailureDiagnostic(rawDiagnostic, true) {
		return category, false
	}
	for _, signal := range []string{"已排队", "正在排队", "排队成功", "已提交", "正在处理", "处理中", "已创建任务", "受理未知", "输入图片", "输入图像", "参考图", "输入参数"} {
		if strings.Contains(diagnostic, signal) {
			return category, false
		}
	}
	checkedError := maps.Clone(providerError)
	for _, field := range []string{"code", "status", "type"} {
		value := providerError[field]
		text := ""
		switch value := value.(type) {
		case nil:
		case string:
			text = strings.ToLower(strings.TrimSpace(value))
		case float64:
			if field != "code" || value != http.StatusBadRequest {
				return category, false
			}
			text = "400"
		default:
			return category, false
		}
		generic := isGenericImageInputRejectionCode(text)
		if field == "type" {
			generic = generic || slices.Contains([]string{"upstream_error", "api_error", "new_api_error", "one_api_error", "server_error", "bad_request", "bad_request_error", "bad_response_status_code"}, text) || temporaryServiceRefusal && text == "openai_error"
		}
		if !generic {
			return category, false
		}
		checkedError[field] = ""
	}
	checkedError["message"] = ""
	checked := maps.Clone(envelope)
	checked["error"] = checkedError
	return category, isImageGatewayFailureMetadata(checked, http.StatusBadRequest, "", 0)
}

// isImageGatewayFailureMetadata checks the complete decoded response, including
// nested metadata that is deliberately omitted from retained public diagnostics.
// A job receipt, output or contradictory rejection must never authorize replay.
func isImageGatewayFailureMetadata(value any, status int, providerCode string, depth int) bool {
	if depth > 12 {
		return false
	}
	switch value := value.(type) {
	case map[string]any:
		statusName := strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
		for field, child := range value {
			name := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(field, "_", ""), "-", ""))
			switch name {
			case "requestid", "xrequestid", "upstreamrequestid", "providerrequestid", "traceid", "spanid", "correlationid", "documentationurl", "docsurl", "helpurl", "supporturl":
				if _, ok := child.(string); child != nil && !ok {
					return false
				}
				continue
			case "param":
				if child != nil && child != "" {
					return false
				}
				continue
			case "success", "issuccess", "accepted", "submitted", "succeeded", "completed":
				if child != nil && child != false {
					return false
				}
				continue
			case "status", "state", "code", "statuscode", "httpstatus", "upstreamstatus", "upstreamstatuscode", "errorcode", "errorstatus":
				if child == nil || child == float64(status) {
					continue
				}
				text, ok := child.(string)
				if !ok {
					return false
				}
				text = strings.ToLower(strings.TrimSpace(text))
				if !isImageGatewayFailureDiagnostic(text, status == http.StatusServiceUnavailable) {
					return false
				}
				if status == http.StatusServiceUnavailable && isImageQuotaUnavailable(text) {
					continue
				}
				switch text {
				case "", "error", "failed", "failure", statusName, strconv.Itoa(status), providerCode:
					continue
				case "upstream_error", "server_error", "api_error", "new_api_error", "one_api_error":
					if name == "code" || name == "errorcode" {
						continue
					}
					return false
				default:
					return false
				}
			case "type", "errortype":
				if child == nil {
					continue
				}
				text, ok := child.(string)
				if !ok {
					return false
				}
				text = strings.ToLower(strings.TrimSpace(text))
				// This is a generic OpenAI envelope type, even for an upstream
				// 5xx. Compound input, policy or receipt types are not exempt.
				if text == "invalid_request_error" {
					continue
				}
				if !isImageGatewayFailureDiagnostic(text, status == http.StatusServiceUnavailable) {
					return false
				}
				if status == http.StatusServiceUnavailable && isImageQuotaUnavailable(text) {
					continue
				}
				switch text {
				case "", providerCode, "upstream_error", "server_error", "api_error", "new_api_error", "one_api_error", "invalid_request_error", statusName:
					continue
				default:
					return false
				}
			}
			if name == "data" {
				if _, object := child.(map[string]any); object {
					if !isImageGatewayFailureMetadata(child, status, providerCode, depth+1) {
						return false
					}
					continue
				}
			}
			executionEvidence := slices.Contains([]string{"id", "data", "generationid", "operationid", "predictionid", "executionid", "runid", "choices", "content", "artifacts", "video", "videos", "audio", "audios", "file", "files", "binary", "bytes", "receipt", "receipts"}, name)
			if executionEvidence || strings.Contains(name, "task") || strings.Contains(name, "job") || strings.Contains(name, "receipt") || strings.Contains(name, "result") || strings.Contains(name, "image") || strings.Contains(name, "output") || strings.Contains(name, "url") || strings.Contains(name, "b64") || strings.Contains(name, "base64") {
				switch child := child.(type) {
				case nil:
				case string:
					if strings.TrimSpace(child) != "" {
						return false
					}
				case []any:
					if len(child) > 0 {
						return false
					}
				case map[string]any:
					if len(child) > 0 {
						return false
					}
				default:
					return false
				}
				continue
			}
			if !isImageGatewayFailureMetadata(field, status, providerCode, depth+1) || !isImageGatewayFailureMetadata(child, status, providerCode, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range value {
			if !isImageGatewayFailureMetadata(child, status, providerCode, depth+1) {
				return false
			}
		}
	case string:
		return isImageGatewayFailureDiagnostic(value, status == http.StatusServiceUnavailable)
	case nil, bool, float64:
	default:
		return false
	}
	return true
}

func isImageGatewayFailureDiagnostic(value string, allowCapacity bool) bool {
	classification := ClassifyAsyncImageFailure(errors.New(value), http.StatusBadRequest).Code
	if classification != 610 && !(allowCapacity && classification == 603) {
		return false
	}
	lowered := strings.ToLower(value)
	for _, signal := range []string{"moderation", "content filter", "censor", "policy", "parameter", "execution_unknown", "submission_unknown", "could not confirm", "could not be confirmed", "could not be determined", "审核", "违规", "不合规", "安全", "结果未知", "受理状态未知"} {
		if strings.Contains(lowered, signal) {
			return false
		}
	}
	for _, signal := range []string{"unauthorized", "unauthenticated", "authentication", "authorization", "permission", "forbidden", "copyright", "api key", "api_key", "access token", "access_token", "invalid", "unsupported", "required", "must be", "not allowed", "bad request", "validation", "task_id", "taskid", "job_id", "jobid", "accepted", "success", "succeeded", "completed", "pending", "running", "processing", "queued", "submitted", "result", "image_url", "b64_json", "base64", "output_url", "参数", "鉴权", "认证", "授权", "无权限", "密钥", "版权", "不支持", "格式错误", "尺寸无效", "已受理", "已接收", "生成成功", "完成生成"} {
		if strings.Contains(lowered, signal) {
			return false
		}
	}
	return true
}

func imageAttemptCompatibilityCode(attempt ImageChannelAttempt) string {
	if !attempt.Dispatched || attempt.FinishedAt <= 0 || attempt.UpstreamTaskID != "" || attempt.Code == 601 {
		return ""
	}
	if attempt.ReferenceFailure && attempt.TransportUsed == "remote" && attempt.Code == 603 && imageReferenceTransportConstraint(attempt.ErrorMessage) == "youtube_url" {
		// The URL transport was rejected, not the account's ability to use
		// this model. Allow one local attempt on the same credential.
		return ""
	}
	if ClassifyAsyncImageFailure(errors.New(attempt.ProviderStatus), attempt.HTTPStatus).Code == 601 {
		return ""
	}
	if attempt.Code == 603 && attempt.HTTPStatus == http.StatusBadRequest && attempt.ErrorMessage == "Upstream image request failed" && isGenericImageInputRejectionCode(attempt.ProviderCode) && isGenericImageInputRejectionCode(attempt.ProviderStatus) {
		return "upstream_image_submission_rejected"
	}
	compatibilityCode := imageAccountCompatibilityCode(attempt.HTTPStatus, attempt.ProviderCode, attempt.ErrorMessage)
	if compatibilityCode == "upstream_image_reference_incompatible" && attempt.Code != 603 {
		// An incomplete rejection must not become a compatibility exclusion
		// when a stored attempt is read back for another routing decision.
		return ""
	}
	if compatibilityCode == "upstream_image_reference_incompatible" && !isGenericImageInputRejectionCode(attempt.ProviderStatus) {
		return ""
	}
	return compatibilityCode
}

func classifyAsyncImageHTTPFailure(ctx context.Context, response *http.Response, statusCodeMapping string, classifyErrorType bool) *AsyncImageFailure {
	if response == nil {
		return ClassifyAsyncImageFailure(errors.New("upstream image response is missing"), 0)
	}
	status := response.StatusCode
	var body []byte
	var readErr error
	if response.Body != nil {
		body, readErr = io.ReadAll(io.LimitReader(response.Body, asyncImageProviderErrorBodyLimit+1))
		CloseResponseBodyGracefully(response)
	}
	bodyTruncated := len(body) > asyncImageProviderErrorBodyLimit
	if bodyTruncated {
		body = body[:asyncImageProviderErrorBodyLimit]
	}

	var envelope struct {
		Error common.RawMessage `json:"error"`
	}
	var providerError struct {
		Code   common.RawMessage `json:"code"`
		Status string            `json:"status"`
		Type   string            `json:"type"`
	}
	if common.Unmarshal(body, &envelope) == nil && common.GetJsonType(envelope.Error) == "object" {
		_ = common.Unmarshal(envelope.Error, &providerError)
	}
	var decoded any
	decodeErr := common.Unmarshal(body, &decoded)
	providerMessage := SanitizeAsyncImageDiagnostic(asyncImageErrorMessage(decoded, 0), asyncImageProviderMessageLimit)
	providerCode := ""
	switch common.GetJsonType(providerError.Code) {
	case "string", "number":
		providerCode = common.JsonRawMessageToString(providerError.Code)
	}
	classificationCode := SanitizeAsyncImageDiagnostic(providerCode, asyncImageProviderCodeLimit)
	if providerCode == "" {
		providerCode = providerError.Type
	}
	providerCode = SanitizeAsyncImageDiagnostic(providerCode, asyncImageProviderCodeLimit)
	providerStatus := SanitizeAsyncImageDiagnostic(providerError.Status, asyncImageProviderCodeLimit)
	if providerCode == "" {
		providerCode = providerStatus
	}
	// OpenAI-compatible gateways may use invalid_request_error as a generic
	// error type even for 5xx responses. Keep it for diagnostics without
	// overriding the HTTP retry policy; explicit provider codes still apply.
	if classifyErrorType && providerError.Type != "invalid_request_error" {
		classificationCode = providerCode
	}

	requestID := ""
	if decoded != nil {
		requestID = findAsyncImageProviderRequestID(decoded, 0)
	}
	if requestID == "" {
		requestID = AsyncImageResponseRequestID(response.Header)
	}
	requestID = SanitizeAsyncImageDiagnostic(requestID, asyncImageProviderRequestIDLimit)

	classificationMessage := providerMessage
	if classificationMessage == "" {
		classificationMessage = "Upstream image request failed"
		if readErr != nil {
			classificationMessage = "Upstream image error response could not be read"
		}
	}
	classificationSignals := strings.TrimSpace(strings.Join([]string{classificationMessage, classificationCode, providerStatus}, " "))
	mappedStatus := types.InitOpenAIError(types.ErrorCodeBadResponseStatusCode, status)
	ResetStatusCode(mappedStatus, statusCodeMapping)
	failure := ClassifyAsyncImageFailure(errors.New(classificationSignals), mappedStatus.StatusCode)
	compatibilityCode := imageAccountCompatibilityCode(status, classificationCode, providerMessage)
	sizeRejection := imageReferenceSizeRejectionPattern.MatchString(providerMessage)
	transportConstraint := imageReferenceTransportConstraint(providerMessage)
	transportRejection := transportConstraint != ""
	referenceTypeAllowed := isGenericImageInputRejectionCode(providerError.Type)
	if failure.Code == 602 || sizeRejection || transportRejection {
		// Gateways may wrap an explicit reference rejection in their own
		// diagnostic type. The complete envelope still has to prove rejection.
		switch strings.ToLower(strings.TrimSpace(providerError.Type)) {
		case "upstream_error", "api_error", "new_api_error", "one_api_error", "bad_request", "bad_request_error", "bad_response_status_code":
			referenceTypeAllowed = true
		case "openai_error":
			referenceTypeAllowed = failure.Code == 602 || transportRejection
		}
	}
	fields, object := decoded.(map[string]any)
	referenceEnvelope := decoded
	referenceCodeAllowed := isGenericImageInputRejectionCode(providerCode)
	if failure.Code == 602 && strings.EqualFold(providerCode, "image_fetch_failed") && object {
		if errorFields, ok := fields["error"].(map[string]any); ok {
			// Some gateways echo credential assignments inside an explicit fetch
			// failure. Remove only those assignments before checking the text;
			// keep every receipt, output, status, and other diagnostic field.
			cleaned := maps.Clone(errorFields)
			if message, ok := cleaned["message"].(string); ok {
				cleaned["message"] = asyncImageNamedCredentialPattern.ReplaceAllString(message, "")
			}
			copy := maps.Clone(fields)
			copy["error"] = cleaned
			referenceEnvelope = copy
			referenceCodeAllowed = true
		}
	}
	explicitReferenceFetch := imageExplicitReferenceFetchPattern.MatchString(providerMessage)
	verifiedReferenceRejection := status == http.StatusBadRequest && readErr == nil && !bodyTruncated && decodeErr == nil && object && referenceCodeAllowed && referenceTypeAllowed && isGenericImageInputRejectionCode(providerStatus) && (failure.Code != 602 || explicitReferenceFetch) && isImageReferenceRejectionEnvelope(referenceEnvelope, 0, transportRejection)
	unverifiedReferenceDiagnostic := !verifiedReferenceRejection && (failure.Code == 602 || status == http.StatusBadRequest && transportRejection)
	if (transportRejection || sizeRejection) && !verifiedReferenceRejection {
		compatibilityCode = ""
	}
	if failure.Code == 602 && !verifiedReferenceRejection {
		failure.Code, failure.InternalCode = 610, "upstream_failed"
	}
	if compatibilityCode == "upstream_image_reference_incompatible" && (!isGenericImageInputRejectionCode(providerCode) || !referenceTypeAllowed || !isGenericImageInputRejectionCode(providerStatus)) {
		compatibilityCode = ""
	}
	// OpenAI error types are normally diagnostic-only, but a policy type must
	// still prevent an explicit compatibility message from authorizing failover.
	if ClassifyAsyncImageFailure(errors.New(providerError.Type), status).Code == 601 {
		compatibilityCode = ""
	}
	if failure.Code != 601 && compatibilityCode != "" {
		failure.Code, failure.InternalCode = 603, compatibilityCode
	}
	// A complete, explicit submission rejection without any diagnostic may use
	// another account. Do not infer this from a read failure or a provider's
	// authentication, policy or input error fields.
	if status == http.StatusBadRequest && readErr == nil && !bodyTruncated && providerMessage == "" && failure.Code == 610 && isGenericImageInputRejectionCode(providerCode) && isGenericImageInputRejectionCode(providerError.Type) && isGenericImageInputRejectionCode(providerStatus) && isUndiagnosedImageSubmissionResponse(body) {
		failure.Code, failure.InternalCode = 603, "upstream_image_submission_rejected"
		failure.Message = "Upstream image request failed"
	}
	failure.HTTPStatus = status
	if providerMessage != "" {
		failure.Message = providerMessage
	}
	failure.Message = SanitizeAsyncImageDiagnostic(failure.Message, asyncImageProviderMessageLimit)
	failure.ProviderCode = providerCode
	failure.ProviderStatus = providerStatus
	failure.UpstreamRequestID = requestID
	failure.RetryAfter = ImageRetryAfter(response.Header.Get("Retry-After"), time.Now())
	if status == http.StatusBadRequest {
		category, rejected := imageSubmissionRejection(decoded)
		if rejected && readErr == nil && !bodyTruncated && decodeErr == nil {
			failure.Code, failure.InternalCode = category, "upstream_request_processing_failed"
			if category == 603 {
				failure.InternalCode = "upstream_capacity_unavailable"
			}
			failure.SubmissionRejected, failure.RetryableHTTPResponse = true, true
		} else if failure.InternalCode == "upstream_failed" && (failure.Code == 603 || category != 0 && failure.Code == 606) {
			failure.Code, failure.InternalCode = 610, "upstream_failed"
		}
	}
	if !classifyErrorType && readErr == nil && !bodyTruncated {
		failure.RetryableHTTPResponse = failure.RetryableHTTPResponse || isRetryableImageGatewayResponse(failure, decoded)
		failure.SubmissionRejected = failure.SubmissionRejected || decodeErr == nil && isImageTaskCreationRejection(failure, decoded)
		if failure.RetryableHTTPResponse && status == http.StatusServiceUnavailable {
			// A validated quota rejection uses the existing transient submission
			// budget, including diagnostics otherwise classified as capacity.
			failure.Code = 606
		}
	}
	unsafeMappedRetry := unverifiedReferenceDiagnostic || status == http.StatusBadRequest && strings.EqualFold(strings.TrimSpace(providerCode), "invalid_request") && strings.EqualFold(strings.TrimSpace(providerMessage), "service error, please try again later.") && !failure.SubmissionRejected
	if unsafeMappedRetry && failure.Code == 606 {
		failure.Code, failure.InternalCode = 610, "upstream_failed"
		failure.RetryableHTTPResponse, failure.SubmissionRejected = false, false
	}
	failure.ReferenceRejectionVerified = verifiedReferenceRejection && (failure.Code == 602 || failure.Code == 603 && failure.InternalCode == "upstream_image_reference_incompatible" && transportRejection)
	return failure
}

// ShouldFallbackGeminiReferenceTransport requires a complete reference
// rejection without a task receipt or output. The caller must also verify
// that fallback is configured and a remote fileData reference was sent.
func ShouldFallbackGeminiReferenceTransport(failure *AsyncImageFailure) bool {
	if failure == nil || failure.HTTPStatus != http.StatusBadRequest || failure.ExecutionUnknown {
		return false
	}
	if failure.Code == 602 && failure.ReferenceRejectionVerified {
		return true
	}
	if failure.Code == 603 && failure.InternalCode == "upstream_image_reference_incompatible" && failure.ReferenceRejectionVerified && imageReferenceTransportConstraint(failure.Message) == "youtube_url" {
		return true
	}
	return false
}

// ClassifyAsyncImageFailure gives policy and reference-network semantics
// precedence over generic input wording. Unknown upstream 400s stay unclassified.
func ClassifyAsyncImageFailure(err error, status int) *AsyncImageFailure {
	var existing *AsyncImageFailure
	if errors.As(err, &existing) {
		return existing
	}
	message := err.Error()
	lowered := strings.ToLower(message)
	code := 610
	var networkError net.Error
	switch {
	case strings.Contains(lowered, "content_policy") || strings.Contains(lowered, "safety") || strings.Contains(lowered, "guardrail") || strings.Contains(lowered, "refusal") || strings.Contains(lowered, "policy violation") || strings.Contains(lowered, "内容安全") || strings.Contains(lowered, "内容审核") || strings.Contains(lowered, "安全审核") || strings.Contains(lowered, "图片审核失败") || strings.Contains(lowered, "政策") || strings.Contains(lowered, "third-party policy"):
		code = 601
	case strings.Contains(lowered, "at most") && strings.Contains(lowered, "images") || strings.Contains(lowered, "too_many_reference_images") || strings.Contains(lowered, "too_many_images"):
		code = 611
	case strings.Contains(lowered, "prompt or input images could not be processed") || strings.Contains(lowered, "prompt_or_input_images_could_not_be_processed") || strings.Contains(lowered, "input_image_processing_failed") || strings.Contains(lowered, "no_image") || strings.Contains(lowered, "输入图片无法"):
		code = 613
	case strings.Contains(lowered, "请上传") || strings.Contains(lowered, "未检测到参考图") || strings.Contains(lowered, "reference images are required") || strings.Contains(lowered, "missing reference image") || strings.Contains(lowered, "reference_image_required") || strings.Contains(lowered, "no_reference_image"):
		code = 612
	case status == http.StatusRequestEntityTooLarge || strings.Contains(lowered, "unsupported_image_dimensions") || strings.Contains(lowered, "invalid_image") || strings.Contains(lowered, "image_url exceeds") || strings.Contains(lowered, "image byte limit exceeded") || strings.Contains(lowered, "image reference byte limit exceeded") || strings.Contains(lowered, "reference image exceeds limit:") || strings.Contains(lowered, "参考图过大") || strings.Contains(lowered, "image too large") || strings.Contains(lowered, "image is too large") || strings.Contains(lowered, "image size exceeds") || strings.Contains(lowered, "prompt cannot exceed") || strings.Contains(lowered, "prompt exceeds") || strings.Contains(lowered, "prompt is too long") || strings.Contains(lowered, "prompt_too_long") || strings.Contains(lowered, "maximum prompt length") || strings.Contains(lowered, "提示词过长") || strings.Contains(lowered, "提示词长度超限"):
		code = 604
	case strings.Contains(lowered, "reference media could not be downloaded") || strings.Contains(lowered, "reference media download") || strings.Contains(lowered, "reference media fetch") || imageReferenceDownloadTimeoutPattern.MatchString(strings.TrimSpace(message)) || strings.Contains(lowered, "image_url fetch") || strings.Contains(lowered, "image reference download") || strings.Contains(lowered, "reference image fetch") || strings.Contains(lowered, "reference image download") || strings.Contains(lowered, "reference material download") || strings.Contains(lowered, "reference material fetch") || strings.Contains(lowered, "reference dns") || strings.Contains(lowered, "fetch image") || strings.Contains(lowered, "参考图拉取") || strings.Contains(lowered, "参考素材下载") || strings.Contains(lowered, "参考素材拉取") || strings.Contains(lowered, "参考素材链接无法访问") || strings.Contains(lowered, "参考图链接无法访问") || strings.Contains(lowered, "无法下载参考图") || strings.Contains(lowered, "参考素材域名解析失败") || strings.Contains(lowered, "国内下载中转失败"):
		code = 602
	case strings.Contains(lowered, "capacity") || strings.Contains(lowered, "quota exhausted") || strings.Contains(lowered, "no eligible image channel") || strings.Contains(lowered, "no eligible image account"):
		code = 603
	case strings.Contains(lowered, "invalid_request") || strings.Contains(lowered, "eligibility"):
		code = 604
	case (status == 0 || status == http.StatusBadRequest) && (strings.Contains(lowered, "服务繁忙,请稍后重试") || strings.Contains(lowered, "服务繁忙，请稍后重试") || strings.Contains(lowered, "asset name service busy, please try again later") || strings.Contains(lowered, "internal error encountered.")):
		code = 606
	case (status == 0 || status == http.StatusBadRequest) && (strings.Contains(lowered, "service timeout, please try again later") || strings.Contains(lowered, "生成超时，请重试") || strings.Contains(lowered, "生成超时,请重试")):
		code = 606
	case status == 0 && (errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout()):
		code = 606
	case status == 429:
		code = 605
	case status >= 500:
		code = 606
	}
	// Upstream error text may echo credentials, signed URLs or private prompts.
	// Persist a stable public explanation instead of that untrusted payload.
	reasons := map[int]string{601: "Upstream content or image review did not pass", 602: "Upstream reference-image fetch failed", 603: "Image execution capacity is unavailable", 604: "Upstream rejected image parameters or dimensions", 605: "Upstream image rate limit exceeded", 606: "Temporary upstream image service failure", 610: "Upstream image request failed", 611: "Upstream reference-image count limit exceeded", 612: "Upstream requires a reference image", 613: "Upstream could not process the prompt or input images"}
	return &AsyncImageFailure{Code: code, InternalCode: "upstream_failed", Message: reasons[code], HTTPStatus: status}
}
