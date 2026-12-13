package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// GeminiLayeringOutputCount measures the billable output of a native Yottsuno
// request. Gemini text and thought parts have no bearing on image charges.
func GeminiLayeringOutputCount(ctx context.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) (int, error) {
	const svgMIME = "image/svg+xml"
	cfg := DefaultImageRuntimeConfig()
	cfg.LayeredSVGOutput = true
	urls := make(map[string]bool)
	inline := make(map[string]bool)
	var svgFile, svgData string
	rasters, pngs := 0, 0
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Thought {
				continue
			}
			var declared, fileURL, data string
			switch {
			case part.FileData != nil:
				declared, fileURL = part.FileData.MimeType, part.FileData.FileUri
				if _, err := ValidateImageReferenceURL(fileURL); err != nil || urls[fileURL] {
					continue
				}
				urls[fileURL] = true
			case part.InlineData != nil:
				declared, data = part.InlineData.MimeType, part.InlineData.Data
				if data == "" || inline[data] {
					continue
				}
				inline[data] = true
			default:
				continue
			}
			mediaType, _, _ := mime.ParseMediaType(declared)
			switch mediaType {
			case svgMIME:
				if info.GeminiImageLayeringMode != dto.ImageOutputSVGLayers || svgFile != "" || svgData != "" {
					return 0, errors.New("upstream must return one SVG for a layered SVG request")
				}
				svgFile, svgData = fileURL, data
			case "image/jpeg", "image/png":
				if data != "" {
					if base64.StdEncoding.DecodedLen(len(data)) > int(cfg.DownloadMaxBytes)+2 {
						continue
					}
					decoded, err := base64.StdEncoding.Strict().DecodeString(data)
					if err != nil {
						continue
					}
					if _, err := ValidateImageBytes(decoded, mediaType, cfg.DownloadMaxBytes, cfg.DownloadMaxPixels); err != nil {
						continue
					}
				}
				rasters++
				if mediaType == "image/png" {
					pngs++
				}
				if rasters > dto.MaxImageLayerResults {
					return 0, fmt.Errorf("upstream returned more than %d layer images", dto.MaxImageLayerResults)
				}
			}
		}
	}
	if info.GeminiImageLayeringMode == dto.ImageOutputLayers {
		if rasters < 2 || pngs == 0 {
			return 0, errors.New("upstream must return multiple layer images including a PNG")
		}
		return rasters, nil
	}
	if (svgFile == "" && svgData == "") || rasters != 1 || pngs != 1 {
		return 0, errors.New("upstream must return one layered SVG and one PNG preview")
	}
	var svg ImageBytes
	var err error
	if svgData != "" {
		svg, err = DownloadImageOutput(ctx, "data:"+svgMIME+";base64,"+svgData, cfg)
	} else {
		svg, err = DownloadYottsunoLayeringResult(ctx, svgFile, info, cfg)
	}
	if err != nil {
		return 0, fmt.Errorf("could not verify upstream SVG layers: %w", err)
	}
	if svg.ContentType != svgMIME || svg.svgRasterLayers < 1 || svg.svgRasterLayers > dto.MaxImageLayerResults {
		return 0, fmt.Errorf("upstream SVG must embed between 1 and %d raster layers", dto.MaxImageLayerResults)
	}
	return svg.svgRasterLayers, nil
}

// DownloadYottsunoLayeringResult uses the channel's transport for its known
// HTTPS origins. File downloads carry no provider credentials or redirects.
func DownloadYottsunoLayeringResult(ctx context.Context, reference string, info *relaycommon.RelayInfo, cfg ImageRuntimeConfig) (ImageBytes, error) {
	if strings.HasPrefix(reference, "data:") {
		return DownloadAsyncImageOutput(ctx, reference, cfg)
	}
	resultURL, err := ValidateImageReferenceURL(reference)
	if err != nil {
		return ImageBytes{}, err
	}
	channelURL, _ := url.Parse(info.ChannelBaseUrl)
	if !sameUpstreamAsyncOrigin(channelURL, resultURL) && !strings.EqualFold(resultURL.Host, "test.yottsuno.online:8100") {
		return ImageBytes{}, errors.New("upstream image uses an unsupported delivery origin")
	}
	shared, err := GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return ImageBytes{}, errors.New("cannot initialize the layering result downloader")
	}
	client := *shared
	client.Timeout = time.Duration(cfg.DownloadTimeout) * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return downloadUpstreamAsyncImage(ctx, &client, resultURL.String(), nil, cfg)
}
