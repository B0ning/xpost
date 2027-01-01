package app

import _ "embed"

// placeholderCardAsset is the approved full-bleed A2 placeholder: 1280x720,
// 10px Gaussian blur of a generic post, with only the "正在解析" label. It is an
// embedded static asset, so serving it never touches upstreams, the card cache,
// or the media quota.
//
//go:embed assets/placeholder-card.png
var placeholderCardAsset []byte

func placeholderCardPNG() ([]byte, error) {
	return placeholderCardAsset, nil
}
