package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
)

type videoParameterRejection struct {
	publicMessage string
	Field         string `json:"field"`
	Value         any    `json:"value,omitempty"`
	Allowed       any    `json:"allowed,omitempty"`
	Reason        string `json:"reason"`
}

func (r *videoParameterRejection) Error() string { return r.publicMessage }

func rejectVideoParameter(field string, value, allowed any, format string, args ...any) error {
	const maxLoggedDurationChoices = 16
	if duration, ok := allowed.(*jsplugin.VideoDurationProfile); ok && len(duration.Values) > maxLoggedDurationChoices {
		allowed = map[string]any{"values": duration.Values[:maxLoggedDurationChoices], "total_values": len(duration.Values)}
	}
	message := fmt.Sprintf(format, args...)
	safeArgs := make([]any, 0, len(args))
	for _, arg := range args {
		safeArgs = append(safeArgs, videoAdmissionLogValue(arg))
	}
	return &videoParameterRejection{
		publicMessage: message, Field: field, Value: videoAdmissionLogValue(value),
		Allowed: allowed, Reason: fmt.Sprintf(format, safeArgs...),
	}
}

type videoCapabilityRejection struct {
	Variant int                      `json:"variant"`
	Mode    string                   `json:"mode"`
	Issue   *videoParameterRejection `json:"issue"`
}

type mixedVideoCapabilityRejection struct {
	Profiles     int                        `json:"profiles"`
	CheckedModes int                        `json:"checked_modes"`
	Rejections   []videoCapabilityRejection `json:"rejections,omitempty"`
}

func (*mixedVideoCapabilityRejection) Error() string {
	return "video request has no compatible public capability variant"
}

func (r *mixedVideoCapabilityRejection) record(variant int, mode string, err error) {
	r.CheckedModes++
	const maxLoggedRejections = 8
	if len(r.Rejections) == maxLoggedRejections {
		return
	}
	var issue *videoParameterRejection
	if !errors.As(err, &issue) {
		issue = &videoParameterRejection{Field: "request", Reason: "video mode rejected the request"}
	}
	r.Rejections = append(r.Rejections, videoCapabilityRejection{Variant: variant, Mode: mode, Issue: issue})
}

var videoAdmissionDimension = regexp.MustCompile(`(?i)^[0-9]{1,10}(?:p|px|k|s|ms|[x*:][0-9]{1,10})$`)

var videoAdmissionTerms = []string{
	"adaptive", "auto", "forward", "backward", "true", "false", "present",
	"image", "video", "audio", "first_frame", "last_frame", "reference",
	"reference_image", "reference_video", "reference_audio", "reference_images", "reference_videos", "reference_audios",
	"text_to_video", "image_to_video", "reference_to_video", "first_last_frame", "edit_video", "extend_video",
	"url", "upload", "asset", "data_uri", "file_id", "voice_id", "unknown",
	"generate_audio", "watermark", "return_last_frame",
}

// Only recognized video controls and source kinds may be written verbatim.
func videoAdmissionLogValue(value any) any {
	switch value := value.(type) {
	case nil, bool, int, int64, float64:
		return value
	case string:
		trimmed := strings.TrimSpace(value)
		if len(value) <= 32 {
			_, numeric := videoNumber(trimmed)
			if trimmed == "" || numeric || videoAdmissionDimension.MatchString(trimmed) || slices.Contains(videoAdmissionTerms, strings.ToLower(trimmed)) {
				return value
			}
		}
		return "[redacted]"
	case []any:
		return "[array]"
	case map[string]any:
		return "[object]"
	case [2]string:
		return []any{videoAdmissionLogValue(value[0]), videoAdmissionLogValue(value[1])}
	default:
		return fmt.Sprintf("[%T]", value)
	}
}

// LogMixedVideoAdmissionRejection records only facts used for capability matching.
func LogMixedVideoAdmissionRejection(ctx context.Context, model, operation string, groups []string, body map[string]any, err error) {
	parameters := make(map[string]any)
	metadata, _ := body["metadata"].(map[string]any)
	for prefix, source := range map[string]map[string]any{"": body, "metadata.": metadata} {
		for _, field := range []string{"resolution", "size", "seconds", "duration", "durationSeconds", "video_duration", "aspect_ratio", "ratio", "aspectRatio", "extension_direction", "generate_audio", "watermark", "return_last_frame"} {
			if value, exists := source[field]; exists {
				parameters[prefix+field] = videoAdmissionLogValue(value)
			}
		}
	}
	detail := map[string]any{"parameters": parameters}
	var rejection *mixedVideoCapabilityRejection
	var issue *videoParameterRejection
	if errors.As(err, &rejection) {
		detail["capability"] = rejection
		switch {
		case rejection.Profiles == 0:
			detail["reason"] = "no public capability profiles available for the model and groups"
		case rejection.CheckedModes == 0:
			detail["reason"] = "no public capability mode supports the operation"
		default:
			detail["reason"] = rejection.Error()
		}
	} else if errors.As(err, &issue) {
		detail["issue"] = issue
	} else {
		detail["reason"] = SanitizeAsyncImageDiagnostic(err.Error(), 256)
	}
	encoded, encodeErr := common.Marshal(detail)
	if encodeErr != nil {
		encoded = []byte(`{"reason":"failed to encode video admission diagnostics"}`)
	}
	logger.LogWarn(ctx, "video_admission_rejected status=400 model=%q operation=%q groups=%q detail=%s", model, operation, groups, encoded)
}
