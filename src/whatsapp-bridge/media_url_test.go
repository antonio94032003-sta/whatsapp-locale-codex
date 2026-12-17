package main

import "testing"

func TestExtractDirectPathPreservesSignature(t *testing.T) {
	const directPath = "/v/document.enc?ccb=11-4&oh=signed%2Bvalue&oe=expiry"
	for _, input := range []string{"https://mmg.whatsapp.net" + directPath, directPath} {
		got, err := extractDirectPathFromURL(input)
		if err != nil || got != directPath {
			t.Errorf("extractDirectPathFromURL(%q) = %q, %v; want %q", input, got, err, directPath)
		}
	}
}
