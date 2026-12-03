package fetch

import "golang.org/x/net/html/charset"

// DecodeHTML returns body as UTF-8, using its BOM, the Content-Type charset or
// a <meta> charset the way browsers do. A page with none of them that isn't
// valid UTF-8 is read as windows-1252.
func DecodeHTML(body []byte, contentType string) []byte {
	enc, name, _ := charset.DetermineEncoding(body, contentType)
	if name == "utf-8" {
		return body
	}
	decoded, err := enc.NewDecoder().Bytes(body)
	if err != nil {
		return body
	}
	return decoded
}
