package handler

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMaskAltSourceCDK(t *testing.T) {
	for uri, want := range map[string]string{
		"/resources/res/altsource/SECRET":              "/resources/res/altsource/***",
		"/resources/res/altsource/SECRET?channel=beta": "/resources/res/altsource/***?channel=beta",
		"/resources/res/altsource/SECRET/ipa/12":       "/resources/res/altsource/***/ipa/12",
		"/resources/res/altsource/icon/12":             "/resources/res/altsource/icon/12",
		"/resources/res/latest?cdk=SECRET":             "/resources/res/latest?cdk=SECRET",
		"/resources/download/key":                      "/resources/download/key",
		"/admin/resources/res/altsource/x":             "/admin/resources/res/altsource/x",
	} {
		require.Equal(t, want, MaskAltSourceCDK(uri), uri)
	}
}
