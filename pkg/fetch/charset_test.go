package fetch

import (
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestDecodeHTML(t *testing.T) {
	latin1 := []byte("<html><head><title>caf\xe9</title></head><body><p>na\xefve</p></body></html>")
	sjis := []byte("<html><head><meta charset=\"shift_jis\"><title>\x93\xfa\x96\x7b</title></head><body></body></html>")
	utf8Page := []byte("<html><head><meta charset=\"utf-8\"><title>café</title></head><body></body></html>")

	for _, tc := range []struct {
		name        string
		body        []byte
		contentType string
		want        string
	}{
		{"Content-Type charset", latin1, "text/html; charset=iso-8859-1", "café"},
		{"meta charset", sjis, "text/html", "日本"},
		{"no declaration, invalid UTF-8", latin1, "text/html", "café"},
		{"BOM", append([]byte("\xef\xbb\xbf"), utf8Page...), "text/html; charset=iso-8859-1", "café"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DecodeHTML(tc.body, tc.contentType)
			assert.True(t, utf8.Valid(got), "%q", got)
			assert.Contains(t, string(got), tc.want)
		})
	}

	t.Run("UTF-8 is returned as is", func(t *testing.T) {
		got := DecodeHTML(utf8Page, "text/html; charset=utf-8")
		assert.Equal(t, &utf8Page[0], &got[0], "no copy for a page that is already UTF-8")
	})
}
