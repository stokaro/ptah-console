package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
)

// scrub redacts runtime credentials from the formats Playwright records.
// A second pass through look still checks every form, including encodings
// this rewrite cannot preserve. The caller refuses the upload on either error.
func scrub(data []byte, secrets []secret, depth int) ([]byte, bool, error) {
	if depth > maxDepth {
		return nil, false, fmt.Errorf("nested deeper than %d levels; cannot redact it", maxDepth)
	}
	switch {
	case bytes.HasPrefix(data, []byte("PK\x03\x04")), bytes.HasPrefix(data, []byte("PK\x05\x06")):
		return scrubZip(data, secrets, depth)
	case bytes.HasPrefix(data, []byte{0x1f, 0x8b}):
		return scrubGzip(data, secrets, depth)
	}

	var out bytes.Buffer
	last := 0
	for _, match := range base64Data.FindAllSubmatchIndex(data, -1) {
		start, end := match[2], match[3]
		payload := data[start:end]
		decoded, err := base64.RawStdEncoding.DecodeString(string(bytes.TrimRight(payload, "=")))
		if err != nil {
			// The scan still checks this stream. It may be a partial match in
			// a binary file rather than a data URL we can rewrite.
			continue
		}
		clean, changed, err := scrub(decoded, secrets, depth+1)
		if err != nil {
			return nil, false, err
		}
		if changed {
			out.Write(data[last:start])
			out.WriteString(base64.StdEncoding.EncodeToString(clean))
			last = end
		}
	}
	if last > 0 {
		out.Write(data[last:])
	}
	clean := data
	if last > 0 {
		clean = out.Bytes()
	}
	for _, secret := range secrets {
		for _, needle := range secret.needles {
			if needle.encoding != "base64" && bytes.Contains(clean, needle.value) {
				clean = bytes.ReplaceAll(clean, needle.value, []byte("[redacted]"))
			}
		}
	}
	return clean, !bytes.Equal(clean, data), nil
}

func scrubZip(data []byte, secrets []secret, depth int) ([]byte, bool, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, false, err
	}
	var out bytes.Buffer
	writer := zip.NewWriter(&out)
	changed := false
	for _, file := range archive.File {
		rewritten, err := scrubZipEntry(writer, file, secrets, depth)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", file.Name, err)
		}
		changed = changed || rewritten
	}
	if err := writer.Close(); err != nil {
		return nil, false, err
	}
	if !changed {
		return data, false, nil
	}
	return out.Bytes(), true, nil
}

func scrubZipEntry(writer *zip.Writer, file *zip.File, secrets []secret, depth int) (bool, error) {
	if file.FileInfo().IsDir() {
		return false, writer.Copy(file)
	}
	reader, err := file.Open()
	if err != nil {
		return false, err
	}
	content, err := readBounded(reader)
	_ = reader.Close() // read to the end or failed; the error is err
	if err != nil {
		return false, err
	}
	clean, changed, err := scrub(content, secrets, depth+1)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, writer.Copy(file)
	}
	header := file.FileHeader
	entry, err := writer.CreateHeader(&header)
	if err != nil {
		return false, err
	}
	_, err = entry.Write(clean)
	return true, err
}

func scrubGzip(data []byte, secrets []secret, depth int) ([]byte, bool, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, false, err
	}
	content, err := readBounded(reader)
	_ = reader.Close() // read to the end or failed; the error is err
	if err != nil {
		return nil, false, err
	}
	clean, changed, err := scrub(content, secrets, depth+1)
	if err != nil || !changed {
		return data, false, err
	}
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, err := writer.Write(clean); err != nil {
		return nil, false, err
	}
	if err := writer.Close(); err != nil {
		return nil, false, err
	}
	return out.Bytes(), true, nil
}

func scrubFile(path string, data []byte, secrets []secret) ([]byte, error) {
	clean, changed, err := scrub(data, secrets, 0)
	if err != nil || !changed {
		return data, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".secretscan-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(clean)
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return clean, os.Rename(file.Name(), path)
}
