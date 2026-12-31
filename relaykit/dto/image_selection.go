package dto

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

type imageModelSizeVariant struct {
	Resolution  string
	AspectRatio string
	Size        string
}

type imageModelSelectionDefaults struct {
	Resolutions              []string
	DefaultResolution        string
	DefaultAspectRatio       string
	ResolutionAspectVariants []imageModelSizeVariant
}

func (d imageModelSelectionDefaults) supportsResolution(value string) bool {
	return slices.Contains(d.Resolutions, value)
}

func (d imageModelSelectionDefaults) sizeFor(resolution, aspectRatio string) (string, bool) {
	for _, variant := range d.ResolutionAspectVariants {
		if variant.Resolution == resolution && variant.AspectRatio == aspectRatio && variant.Size != "" {
			return variant.Size, true
		}
	}
	return "", false
}

var (
	gptImage2SelectionVariants = []imageModelSizeVariant{
		{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
		{Resolution: "1K", AspectRatio: "16:9", Size: "1536x864"},
		{Resolution: "1K", AspectRatio: "9:16", Size: "864x1536"},
		{Resolution: "1K", AspectRatio: "3:4", Size: "1024x1360"},
		{Resolution: "1K", AspectRatio: "4:3", Size: "1360x1024"},
		{Resolution: "1K", AspectRatio: "3:2", Size: "1536x1024"},
		{Resolution: "1K", AspectRatio: "2:3", Size: "1024x1536"},
		{Resolution: "1K", AspectRatio: "5:4", Size: "1280x1024"},
		{Resolution: "1K", AspectRatio: "4:5", Size: "1024x1280"},
		{Resolution: "1K", AspectRatio: "2:1", Size: "1536x768"},
		{Resolution: "1K", AspectRatio: "1:2", Size: "768x1536"},
		{Resolution: "1K", AspectRatio: "3:1", Size: "1536x512"},
		{Resolution: "1K", AspectRatio: "1:3", Size: "512x1536"},
		{Resolution: "1K", AspectRatio: "21:9", Size: "1792x768"},
		{Resolution: "1K", AspectRatio: "9:21", Size: "768x1792"},
		{Resolution: "1K", AspectRatio: "auto", Size: "auto"},
		{Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440"},
		{Resolution: "2K", AspectRatio: "16:9", Size: "2048x1152"},
		{Resolution: "2K", AspectRatio: "9:16", Size: "1152x2048"},
		{Resolution: "2K", AspectRatio: "3:4", Size: "1248x1664"},
		{Resolution: "2K", AspectRatio: "4:3", Size: "1664x1248"},
		{Resolution: "2K", AspectRatio: "3:2", Size: "1920x1280"},
		{Resolution: "2K", AspectRatio: "2:3", Size: "1280x1920"},
		{Resolution: "2K", AspectRatio: "5:4", Size: "1600x1280"},
		{Resolution: "2K", AspectRatio: "4:5", Size: "1280x1600"},
		{Resolution: "2K", AspectRatio: "2:1", Size: "2048x1024"},
		{Resolution: "2K", AspectRatio: "1:2", Size: "1024x2048"},
		{Resolution: "2K", AspectRatio: "3:1", Size: "1920x640"},
		{Resolution: "2K", AspectRatio: "1:3", Size: "640x1920"},
		{Resolution: "2K", AspectRatio: "21:9", Size: "2016x864"},
		{Resolution: "2K", AspectRatio: "9:21", Size: "864x2016"},
		{Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880"},
		{Resolution: "4K", AspectRatio: "16:9", Size: "3840x2160"},
		{Resolution: "4K", AspectRatio: "9:16", Size: "2160x3840"},
		{Resolution: "4K", AspectRatio: "3:4", Size: "2448x3264"},
		{Resolution: "4K", AspectRatio: "4:3", Size: "3264x2448"},
	}
	gptImageSelectionVariants = []imageModelSizeVariant{
		{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
		{Resolution: "1K", AspectRatio: "3:2", Size: "1536x1024"},
		{Resolution: "1K", AspectRatio: "2:3", Size: "1024x1536"},
	}
)

// imageModelSelectionDefaultsForModel mirrors the catalog defaults from
// common.ImageModelCapabilitiesForModel so relaykit stays independent of the
// host module.
func imageModelSelectionDefaultsForModel(model string) imageModelSelectionDefaults {
	normalized := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	switch {
	case strings.HasSuffix(normalized, "nano-banana-2") || strings.Contains(normalized, "gemini-3.1-flash-image"):
		return imageModelSelectionDefaults{
			Resolutions:        []string{"512", "1K", "2K", "4K"},
			DefaultResolution:  "1K",
			DefaultAspectRatio: "auto",
		}
	case strings.Contains(normalized, "nano-banana-pro") || strings.Contains(normalized, "gemini-3-pro-image") || strings.Contains(normalized, "gemini-3.1-pro-image"):
		return imageModelSelectionDefaults{
			Resolutions:        []string{"1K", "2K", "4K"},
			DefaultResolution:  "1K",
			DefaultAspectRatio: "auto",
		}
	case (strings.HasPrefix(normalized, "gemini-") && (strings.Contains(normalized, "image") || strings.Contains(normalized, "image-generation"))) ||
		strings.HasPrefix(normalized, "gemini-2.0-flash-exp") || strings.Contains(normalized, "nano-banana"):
		return imageModelSelectionDefaults{
			Resolutions:        []string{"1K"},
			DefaultResolution:  "1K",
			DefaultAspectRatio: "auto",
		}
	case strings.HasPrefix(normalized, "imagen-"):
		return imageModelSelectionDefaults{
			Resolutions:        []string{"1K", "2K"},
			DefaultResolution:  "1K",
			DefaultAspectRatio: "1:1",
		}
	case strings.HasPrefix(normalized, "gpt-image-2"):
		return imageModelSelectionDefaults{
			Resolutions:              []string{"1K", "2K", "4K"},
			ResolutionAspectVariants: gptImage2SelectionVariants,
		}
	case strings.HasPrefix(normalized, "gpt-image-"):
		return imageModelSelectionDefaults{
			Resolutions:              []string{"1K"},
			ResolutionAspectVariants: gptImageSelectionVariants,
		}
	default:
		return imageModelSelectionDefaults{}
	}
}

// NormalizeImageSelectionRequirement resolves model-neutral image controls to
// one canonical capability requirement and retains it for billing.
func (request *ImageRequest) NormalizeImageSelectionRequirement(model string, operation ImageOperation) (*ImageSelectionRequirement, error) {
	requirement, err := ResolveImageSelectionRequirementWithModelDefaults(request, model, operation)
	if err != nil {
		return nil, err
	}
	request.imageSelectionRequirement = &requirement
	return &requirement, nil
}

func (request *ImageRequest) SetImageSelectionRequirement(requirement ImageSelectionRequirement) error {
	normalized, err := requirement.Normalize()
	if err != nil {
		return err
	}
	request.imageSelectionRequirement = &normalized
	return nil
}

func (request *ImageRequest) ImageSelectionRequirement() (ImageSelectionRequirement, bool) {
	if request == nil || request.imageSelectionRequirement == nil {
		return ImageSelectionRequirement{}, false
	}
	return *request.imageSelectionRequirement, true
}

func (request *ImageRequest) imageBillingResolution() string {
	if request == nil || request.imageSelectionRequirement == nil {
		return ""
	}
	return request.imageSelectionRequirement.Resolution
}

// ResolveImageSelectionRequirement is pure so middleware can inspect a reusable
// request body without changing the request later decoded by the relay.
func ResolveImageSelectionRequirement(request *ImageRequest, model string, operation ImageOperation) (ImageSelectionRequirement, error) {
	return resolveImageSelectionRequirement(request, model, operation, false)
}

// ResolveImageSelectionRequirementWithModelDefaults is used after channel
// selection (or by legacy callers that do not have an explicit routing
// profile). It applies the model catalog's defaults only after the request has
// had a chance to select an explicit channel profile.
func ResolveImageSelectionRequirementWithModelDefaults(request *ImageRequest, model string, operation ImageOperation) (ImageSelectionRequirement, error) {
	return resolveImageSelectionRequirement(request, model, operation, true)
}

func resolveImageSelectionRequirement(request *ImageRequest, model string, operation ImageOperation, applyModelDefaults bool) (ImageSelectionRequirement, error) {
	if request == nil {
		return ImageSelectionRequirement{}, fmt.Errorf("image request is required")
	}
	if strings.TrimSpace(model) == "" {
		model = request.Model
	}

	resolution, hasResolution, err := imageRequestExtraString(request, "resolution")
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	aspectRatio, hasAspectRatio, err := imageRequestExtraString(request, "aspect_ratio")
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	outputFormat, err := imageRequestRawString(request.OutputFormat, "output_format")
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	outputCount := uint(1)
	if request.N != nil {
		outputCount = *request.N
	}
	providerOutputCount, hasProviderOutputCount, err := imageRequestProviderOutputCount(request)
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	if hasProviderOutputCount && providerOutputCount > outputCount {
		outputCount = providerOutputCount
	}
	imageURLs, err := request.ImageInputURLs()
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	referenceImageCount := len(imageURLs)
	if referenceImageCount == 0 && imageRequestRawPresent(request.Image) {
		referenceImageCount = 1
	}
	multipartReferenceImageCount, multipartHasMask := request.MultipartImageSelectionMeta()
	if multipartReferenceImageCount > referenceImageCount {
		referenceImageCount = multipartReferenceImageCount
	}
	optionalParameters := make([]string, 0, 12)
	optionalValues := make(map[string]json.RawMessage)
	addOptionalValue := func(name string, raw json.RawMessage) {
		if !imageRequestRawPresent(raw) {
			return
		}
		optionalParameters = append(optionalParameters, name)
		optionalValues[name] = append(json.RawMessage(nil), bytes.TrimSpace(raw)...)
	}
	if request.Watermark != nil {
		raw, marshalErr := kitutil.Marshal(*request.Watermark)
		if marshalErr != nil {
			return ImageSelectionRequirement{}, fmt.Errorf("encode watermark: %w", marshalErr)
		}
		addOptionalValue("watermark", raw)
	}
	for _, parameter := range []struct {
		name string
		raw  json.RawMessage
	}{
		{name: "output_compression", raw: request.OutputCompression},
		{name: "background", raw: request.Background},
		{name: "moderation", raw: request.Moderation},
		{name: "style", raw: request.Style},
		{name: "user", raw: request.User},
		{name: "extra_fields", raw: request.ExtraFields},
		{name: "partial_images", raw: request.PartialImages},
		{name: "input_fidelity", raw: request.InputFidelity},
		{name: "watermark_enabled", raw: request.WatermarkEnabled},
		{name: "user_id", raw: request.UserId},
	} {
		addOptionalValue(parameter.name, parameter.raw)
	}
	for name, raw := range request.Extra {
		if name == "resolution" || name == "aspect_ratio" {
			continue
		}
		addOptionalValue(name, raw)
	}
	if len(optionalValues) == 0 {
		optionalValues = nil
	}
	requirement, err := (ImageSelectionRequirement{
		Operation:           operation,
		Resolution:          resolution,
		AspectRatio:         aspectRatio,
		Size:                request.Size,
		Quality:             request.Quality,
		OutputFormat:        outputFormat,
		N:                   outputCount,
		ReferenceImageCount: referenceImageCount,
		OptionalParameters:  optionalParameters,
		OptionalValues:      optionalValues,
		HasMask:             imageRequestRawPresent(request.Mask) || multipartHasMask,
	}).Normalize()
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	capabilities := imageModelSelectionDefaultsForModel(model)
	if applyModelDefaults && requirement.Size != "" && len(capabilities.ResolutionAspectVariants) > 0 {
		for _, variant := range capabilities.ResolutionAspectVariants {
			if variant.Size != requirement.Size {
				continue
			}
			// Catalog entries are defaults, not provider-independent constraints.
			if !hasResolution {
				requirement.Resolution = variant.Resolution
			}
			if !hasAspectRatio {
				requirement.AspectRatio = variant.AspectRatio
			}
			break
		}
	}

	if applyModelDefaults && requirement.Resolution == "" && len(capabilities.Resolutions) > 0 {
		requirement.Resolution = strings.ToUpper(strings.TrimSpace(capabilities.DefaultResolution))
		if requirement.Resolution == "" && capabilities.supportsResolution("1K") {
			requirement.Resolution = "1K"
		}
	}

	if applyModelDefaults && len(capabilities.ResolutionAspectVariants) > 0 && (hasResolution || hasAspectRatio) {
		if requirement.Resolution == "" {
			requirement.Resolution = "1K"
		}
		if requirement.AspectRatio == "" {
			requirement.AspectRatio = strings.ToLower(strings.TrimSpace(capabilities.DefaultAspectRatio))
			if requirement.AspectRatio == "" {
				requirement.AspectRatio = "1:1"
			}
		}
		if requirement.Size == "" {
			if size, ok := capabilities.sizeFor(requirement.Resolution, requirement.AspectRatio); ok {
				requirement.Size = size
			}
		}
	}

	normalized, err := requirement.Normalize()
	if err != nil {
		return ImageSelectionRequirement{}, err
	}
	return normalized, nil
}

func imageRequestProviderOutputCount(request *ImageRequest) (uint, bool, error) {
	if request == nil || len(request.Extra) == 0 {
		return 0, false, nil
	}
	type countLocation struct {
		container string
		key       string
	}
	locations := []countLocation{
		{key: "batch_size"},
		{key: "num_outputs"},
		{container: "parameters", key: "n"},
		{container: "parameters", key: "sampleCount"},
		{container: "parameters", key: "sample_count"},
		{container: "generationConfig", key: "candidateCount"},
		{container: "generationConfig", key: "candidate_count"},
		{container: "input", key: "num_outputs"},
		{container: "input", key: "n"},
	}
	selected := uint(0)
	found := false
	for _, location := range locations {
		container := request.Extra
		field := location.key
		if location.container != "" {
			rawContainer, ok := request.Extra[location.container]
			if !ok {
				continue
			}
			if kitutil.GetJsonType(rawContainer) != "object" {
				return 0, false, fmt.Errorf("%s must be an object", location.container)
			}
			container = make(map[string]json.RawMessage)
			if err := kitutil.Unmarshal(rawContainer, &container); err != nil {
				return 0, false, fmt.Errorf("%s must be an object", location.container)
			}
			field = location.container + "." + location.key
		}
		raw, ok := container[location.key]
		if !ok {
			continue
		}
		if kitutil.GetJsonType(raw) != "number" {
			return 0, false, fmt.Errorf("%s must be an integer between 1 and %d", field, MaxImageN)
		}
		count, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || count == 0 || count > uint64(MaxImageN) {
			return 0, false, fmt.Errorf("%s must be an integer between 1 and %d", field, MaxImageN)
		}
		if uint(count) > selected {
			selected = uint(count)
		}
		found = true
	}
	return selected, found, nil
}

func imageRequestRawPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && kitutil.GetJsonType(trimmed) != "null"
}

func imageRequestRawString(raw json.RawMessage, field string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || kitutil.GetJsonType(trimmed) == "null" {
		return "", nil
	}
	if kitutil.GetJsonType(trimmed) != "string" {
		return "", fmt.Errorf("%s must be a string", field)
	}
	var value string
	if err := kitutil.Unmarshal(trimmed, &value); err != nil {
		return "", fmt.Errorf("%s must be a string: %w", field, err)
	}
	return strings.TrimSpace(value), nil
}

func imageRequestExtraString(request *ImageRequest, field string) (string, bool, error) {
	if request.Extra == nil {
		return "", false, nil
	}
	raw, exists := request.Extra[field]
	if !exists || kitutil.GetJsonType(raw) == "null" {
		return "", false, nil
	}
	if kitutil.GetJsonType(raw) != "string" {
		return "", true, fmt.Errorf("%s must be a string", field)
	}
	var value string
	if err := kitutil.Unmarshal(raw, &value); err != nil {
		return "", true, fmt.Errorf("%s must be a string: %w", field, err)
	}
	value = strings.TrimSpace(value)
	return value, value != "", nil
}
