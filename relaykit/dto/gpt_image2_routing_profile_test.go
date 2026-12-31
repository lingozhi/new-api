package dto

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGPTImage2ProductionProfileValidatesAndRoutesTheCompleteMatrix(t *testing.T) {
	defaults := imageModelSelectionDefaultsForModel("gpt-image-2")
	combinations := make([]ImageRoutingCombination, 0, len(defaults.ResolutionAspectVariants))
	aspectRatios := make([]string, 0, len(defaults.ResolutionAspectVariants))
	sizes := make([]string, 0, len(defaults.ResolutionAspectVariants))
	for _, variant := range defaults.ResolutionAspectVariants {
		combinations = append(combinations, ImageRoutingCombination{
			Operation:   ImageOperationGeneration,
			Resolution:  variant.Resolution,
			AspectRatio: variant.AspectRatio,
			Size:        variant.Size,
		})
		if variant.AspectRatio != "" && !slices.Contains(aspectRatios, variant.AspectRatio) {
			aspectRatios = append(aspectRatios, variant.AspectRatio)
		}
		if variant.Size != "" && !slices.Contains(sizes, variant.Size) {
			sizes = append(sizes, variant.Size)
		}
	}
	require.Len(t, combinations, 36)

	config := &ImageRoutingConfig{
		Version: ImageRoutingVersion1,
		Profiles: []ImageRoutingProfile{{
			Model:               "gpt-image-2",
			Protocol:            ImageRoutingProtocolImagesGenerations,
			UpstreamPath:        "/v1/images/generations",
			Operations:          []ImageOperation{ImageOperationGeneration},
			Resolutions:         append([]string(nil), defaults.Resolutions...),
			AspectRatios:        aspectRatios,
			Sizes:               sizes,
			DefaultResolution:   "1K",
			DefaultAspectRatio:  "auto",
			DefaultSize:         "auto",
			MaxOutputImages:     1,
			AllowedCombinations: combinations,
			VerificationStatus:  ImageRoutingVerificationProductionVerified,
		}},
	}

	require.NoError(t, config.Validate())
	for _, combination := range combinations {
		assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
			Operation:   ImageOperationGeneration,
			Resolution:  combination.Resolution,
			AspectRatio: combination.AspectRatio,
			Size:        combination.Size,
		}), "%s %s %s", combination.Resolution, combination.AspectRatio, combination.Size)
	}
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "2K",
		AspectRatio: "auto",
	}))
}

func TestGPTImage2ProductionProfileAllowsContractAutoTupleWithoutInventingDefaults(t *testing.T) {
	profile := ImageRoutingProfile{
		Model:              "gpt-image-2",
		Protocol:           ImageRoutingProtocolImagesGenerations,
		UpstreamPath:       "/v1/images/generations",
		Operations:         []ImageOperation{ImageOperationGeneration},
		Resolutions:        []string{"1K", "2K"},
		AspectRatios:       []string{"auto", "1:1"},
		Sizes:              []string{"auto", "1024x1024", "1440x1440"},
		DefaultSize:        "auto",
		MaxOutputImages:    1,
		VerificationStatus: ImageRoutingVerificationProductionVerified,
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration, Size: "auto"},
			{Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Operation: ImageOperationGeneration, Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440"},
		},
	}
	config := &ImageRoutingConfig{
		Version:  ImageRoutingVersion1,
		Profiles: []ImageRoutingProfile{profile},
	}

	require.NoError(t, config.Validate())

	auto, err := profile.ApplyDefaults(ImageSelectionRequirement{
		Operation: ImageOperationGeneration,
		Size:      "auto",
		N:         1,
	})
	require.NoError(t, err)
	assert.Equal(t, "", auto.Resolution)
	assert.Equal(t, "", auto.AspectRatio)
	assert.Equal(t, "auto", auto.Size)

	explicitAuto, err := profile.ApplyDefaults(ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "1K",
		AspectRatio: "auto",
		N:           1,
	})
	require.NoError(t, err)
	assert.Equal(t, "1K", explicitAuto.Resolution)
	assert.Equal(t, "auto", explicitAuto.AspectRatio)
	assert.Equal(t, "auto", explicitAuto.Size)
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "2K",
		AspectRatio: "auto",
		Size:        "auto",
		N:           1,
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "4K",
		AspectRatio: "3:2",
		N:           1,
	}))

	negativeCases := []struct {
		name   string
		mutate func(*ImageRoutingProfile)
	}{
		{
			name: "another model cannot omit defaults",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.Model = "future-image-model"
			},
		},
		{
			name: "image editing cannot omit defaults",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.Protocol = ImageRoutingProtocolImagesEdits
				candidate.UpstreamPath = "/v1/images/edits"
				candidate.Operations = []ImageOperation{ImageOperationEdit}
				for index := range candidate.AllowedCombinations {
					candidate.AllowedCombinations[index].Operation = ImageOperationEdit
				}
			},
		},
		{
			name: "mixed operations cannot omit defaults",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.Operations = []ImageOperation{ImageOperationGeneration, ImageOperationEdit}
			},
		},
		{
			name: "missing auto size default cannot omit defaults",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.DefaultSize = ""
			},
		},
	}
	for _, testCase := range negativeCases {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := profile
			candidate.Operations = append([]ImageOperation(nil), profile.Operations...)
			candidate.AllowedCombinations = append(
				[]ImageRoutingCombination(nil),
				profile.AllowedCombinations...,
			)
			testCase.mutate(&candidate)
			err := (&ImageRoutingConfig{
				Version:  ImageRoutingVersion1,
				Profiles: []ImageRoutingProfile{candidate},
			}).Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, "default_resolution is required")
		})
	}

	t.Run("mixed operations cannot restore the contract auto sentinel with explicit defaults", func(t *testing.T) {
		candidate := profile
		candidate.Operations = []ImageOperation{ImageOperationGeneration, ImageOperationEdit}
		candidate.DefaultResolution = "1K"
		candidate.DefaultAspectRatio = "auto"
		candidate.AllowedCombinations = append(
			append([]ImageRoutingCombination(nil), profile.AllowedCombinations...),
			ImageRoutingCombination{
				Operation:   ImageOperationEdit,
				Resolution:  "1K",
				AspectRatio: "1:1",
				Size:        "1024x1024",
			},
		)
		err := (&ImageRoutingConfig{
			Version:  ImageRoutingVersion1,
			Profiles: []ImageRoutingProfile{candidate},
		}).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "bind resolution to a size")
	})

	t.Run("contract auto sentinel cannot carry output controls", func(t *testing.T) {
		candidate := profile
		candidate.DefaultResolution = "1K"
		candidate.DefaultAspectRatio = "auto"
		candidate.OutputFormats = []string{"png"}
		candidate.DefaultOutputFormat = "png"
		candidate.AllowedCombinations = append(
			[]ImageRoutingCombination(nil),
			profile.AllowedCombinations...,
		)
		candidate.AllowedCombinations[0].OutputFormat = "png"
		err := (&ImageRoutingConfig{
			Version:  ImageRoutingVersion1,
			Profiles: []ImageRoutingProfile{candidate},
		}).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "bind resolution to a size")
	})

	for _, testCase := range []struct {
		name        string
		configure   func(*ImageRoutingProfile)
		requirement ImageSelectionRequirement
	}{
		{
			name: "contract auto sentinel cannot borrow a declared quality",
			configure: func(candidate *ImageRoutingProfile) {
				candidate.Qualities = []string{"high"}
				candidate.DefaultQuality = "high"
				for index := 1; index < len(candidate.AllowedCombinations); index++ {
					candidate.AllowedCombinations[index].Quality = "high"
				}
			},
			requirement: ImageSelectionRequirement{
				Operation: ImageOperationGeneration,
				Size:      "auto",
				Quality:   "high",
				N:         1,
			},
		},
		{
			name: "contract auto sentinel cannot borrow a declared output format",
			configure: func(candidate *ImageRoutingProfile) {
				candidate.OutputFormats = []string{"png"}
				candidate.DefaultOutputFormat = "png"
				for index := 1; index < len(candidate.AllowedCombinations); index++ {
					candidate.AllowedCombinations[index].OutputFormat = "png"
				}
			},
			requirement: ImageSelectionRequirement{
				Operation:    ImageOperationGeneration,
				Size:         "auto",
				OutputFormat: "png",
				N:            1,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := profile
			candidate.AllowedCombinations = append(
				[]ImageRoutingCombination(nil),
				profile.AllowedCombinations...,
			)
			testCase.configure(&candidate)
			config := &ImageRoutingConfig{
				Version:  ImageRoutingVersion1,
				Profiles: []ImageRoutingProfile{candidate},
			}

			err := config.Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, "default image tuple")

		})
	}

	for _, testCase := range []struct {
		name        string
		configure   func(*ImageRoutingProfile)
		requirement ImageSelectionRequirement
	}{
		{
			name: "exact auto geometry cannot borrow a declared quality",
			configure: func(candidate *ImageRoutingProfile) {
				candidate.Qualities = []string{"high"}
				candidate.DefaultQuality = "high"
				for index := 1; index < len(candidate.AllowedCombinations); index++ {
					candidate.AllowedCombinations[index].Quality = "high"
				}
			},
			requirement: ImageSelectionRequirement{
				Operation:   ImageOperationGeneration,
				Resolution:  "1K",
				AspectRatio: "auto",
				Size:        "auto",
				Quality:     "high",
				N:           1,
			},
		},
		{
			name: "exact auto geometry cannot borrow a declared output format",
			configure: func(candidate *ImageRoutingProfile) {
				candidate.OutputFormats = []string{"png"}
				candidate.DefaultOutputFormat = "png"
				for index := 1; index < len(candidate.AllowedCombinations); index++ {
					candidate.AllowedCombinations[index].OutputFormat = "png"
				}
			},
			requirement: ImageSelectionRequirement{
				Operation:    ImageOperationGeneration,
				Resolution:   "1K",
				AspectRatio:  "auto",
				Size:         "auto",
				OutputFormat: "png",
				N:            1,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := profile
			candidate.DefaultResolution = "1K"
			candidate.DefaultAspectRatio = "auto"
			candidate.AllowedCombinations = append(
				[]ImageRoutingCombination(nil),
				profile.AllowedCombinations...,
			)
			candidate.AllowedCombinations[0] = ImageRoutingCombination{
				Operation:   ImageOperationGeneration,
				Resolution:  "1K",
				AspectRatio: "auto",
				Size:        "auto",
			}
			testCase.configure(&candidate)
			config := &ImageRoutingConfig{
				Version:  ImageRoutingVersion1,
				Profiles: []ImageRoutingProfile{candidate},
			}

			err := config.Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, "default image tuple")

		})
	}
}

func TestGPTImage2ProductionProfileAllowsEditAutoTupleAlongsideGeneration(t *testing.T) {
	profile := ImageRoutingProfile{
		Model:              "gpt-image-2",
		Protocol:           ImageRoutingProtocolImagesGenerations,
		UpstreamPath:       "/v1/images/generations",
		Operations:         []ImageOperation{ImageOperationGeneration, ImageOperationEdit},
		Resolutions:        []string{"1K", "2K"},
		AspectRatios:       []string{"auto", "1:1"},
		Sizes:              []string{"auto", "1024x1024", "1440x1440"},
		DefaultResolution:  "1K",
		DefaultAspectRatio: "auto",
		DefaultSize:        "auto",
		MaxOutputImages:    1,
		MaxReferenceImages: 16,
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration, Size: "auto"},
			{Operation: ImageOperationEdit, Size: "auto"},
			{Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Operation: ImageOperationEdit, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Operation: ImageOperationGeneration, Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440"},
			{Operation: ImageOperationEdit, Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440"},
		},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{profile}}
	require.NoError(t, config.Validate())
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationEdit, Size: "auto", ReferenceImageCount: 1, N: 1,
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationEdit, Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440", ReferenceImageCount: 1, N: 1,
	}))
}
