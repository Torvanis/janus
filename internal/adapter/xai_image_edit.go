package adapter

import "strings"

// XAIImageEditMaxImages is the most source images one xAI image edit takes
// (docs.x.ai "Multi-Image Editing": "Use up to five source images for a
// single image edit", checked 2026-11-23).
const XAIImageEditMaxImages = 5

// IsXAIImageEditModel reports an xAI image model that edits pictures: the
// Grok Imagine image family (grok-imagine-image, grok-imagine-image-2.0,
// ...). docs.x.ai documents /v1/images/edits for these only; older xAI
// image models (grok-2-image) are left unknown.
func IsXAIImageEditModel(native string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(native)), "grok-imagine-image")
}
