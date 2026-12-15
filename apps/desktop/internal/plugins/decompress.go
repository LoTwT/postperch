package plugins

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// parseContentEncoding inspects ALL Content-Encoding response headers (F20) and rejects
// multiple headers, comma-stacked encodings, and unknown encodings with ErrUnsupportedEncoding.
func parseContentEncoding(headers http.Header) (string, error) {
	values := headers.Values("Content-Encoding")
	if len(values) == 0 {
		return "identity", nil
	}
	if len(values) > 1 {
		return "", fmt.Errorf("%w: multiple Content-Encoding headers (%d)", ErrUnsupportedEncoding, len(values))
	}
	raw := values[0]
	if strings.Contains(raw, ",") {
		return "", fmt.Errorf("%w: stacked Content-Encoding %q", ErrUnsupportedEncoding, raw)
	}
	enc := strings.ToLower(strings.TrimSpace(raw))
	switch enc {
	case "", "identity":
		return "identity", nil
	case "gzip", "x-gzip":
		return "gzip", nil
	case "deflate":
		return "deflate", nil
	default:
		return "", fmt.Errorf("%w: %q", ErrUnsupportedEncoding, enc)
	}
}

// strictLimitReader enforces a hard byte ceiling on an input stream and returns
// ErrResponseTooLarge as soon as byte limit+1 is observed, preventing silent EOF truncation
// at multi-member gzip boundaries.
type strictLimitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (s *strictLimitReader) Read(p []byte) (int, error) {
	if s.exceeded {
		return 0, ErrResponseTooLarge
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := s.limit - s.read
	if rem <= 0 {
		var probe [1]byte
		n, err := s.r.Read(probe[:])
		if n > 0 {
			s.read += int64(n)
			s.exceeded = true
			return 0, ErrResponseTooLarge
		}
		return 0, err
	}
	maxRead := rem + 1
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := s.r.Read(p)
	s.read += int64(n)
	if s.read > s.limit {
		s.exceeded = true
		return 0, ErrResponseTooLarge
	}
	return n, err
}

// readBounded reads up to maxBytes from r. If r yields even 1 byte beyond maxBytes,
// readBounded returns ErrResponseTooLarge immediately without exposing partial data.
func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	var buf bytes.Buffer
	chunkSize := int64(32 * 1024)
	if maxBytes+1 < chunkSize {
		chunkSize = maxBytes + 1
	}
	tmp := make([]byte, chunkSize)
	for {
		remaining := maxBytes - int64(buf.Len())
		toRead := remaining + 1
		if toRead > int64(len(tmp)) {
			toRead = int64(len(tmp))
		}
		n, err := r.Read(tmp[:toRead])
		if n > 0 {
			if int64(buf.Len())+int64(n) > maxBytes {
				return nil, ErrResponseTooLarge
			}
			buf.Write(tmp[:n])
		}
		if err == io.EOF {
			return buf.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// decompressAndLimitResponse implements R2-a / F20 host-controlled decompression:
//  1. Validates all Content-Encoding header lines (rejects stacked/multiple/unknown encodings).
//  2. Enforces explicit hard byte ceilings on BOTH compressed input and decompressed output.
//  3. Handles multi-member gzip streams without silent truncation at member boundaries.
//  4. Clears Content-Encoding and sets resp.Uncompressed = true on success.
func decompressAndLimitResponse(resp *http.Response, maxCompressedBytes, maxDecompressedBytes int64) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	origBody := resp.Body
	defer origBody.Close()

	if maxDecompressedBytes <= 0 {
		maxDecompressedBytes = DefaultMaxResponseBytes
	}
	if maxCompressedBytes <= 0 {
		maxCompressedBytes = maxDecompressedBytes
	}

	enc, err := parseContentEncoding(resp.Header)
	if err != nil {
		return nil, err
	}

	var decoded []byte
	switch enc {
	case "identity":
		decoded, err = readBounded(origBody, maxDecompressedBytes)
		if err != nil {
			return nil, err
		}

	case "gzip":
		compLimit := &strictLimitReader{
			r:     origBody,
			limit: maxCompressedBytes,
		}
		gz, gzErr := gzip.NewReader(compLimit)
		if gzErr != nil {
			if compLimit.exceeded || errors.Is(gzErr, ErrResponseTooLarge) {
				return nil, ErrResponseTooLarge
			}
			if isTransportOrContextErr(gzErr) {
				return nil, gzErr
			}
			// Empty body with Content-Encoding: gzip (e.g., 204 / 304 / HEAD) returns io.EOF.
			if errors.Is(gzErr, io.EOF) && compLimit.read == 0 {
				decoded = nil
			} else {
				return nil, fmt.Errorf("%w: invalid gzip stream: %v", ErrUnsupportedEncoding, gzErr)
			}
		} else {
			decoded, err = readBounded(gz, maxDecompressedBytes)
			closeErr := gz.Close()
			if compLimit.exceeded || errors.Is(err, ErrResponseTooLarge) {
				return nil, ErrResponseTooLarge
			}
			if err != nil {
				if isTransportOrContextErr(err) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: gzip decode failed: %v", ErrUnsupportedEncoding, err)
			}
			if closeErr != nil {
				if compLimit.exceeded || errors.Is(closeErr, ErrResponseTooLarge) {
					return nil, ErrResponseTooLarge
				}
				return nil, fmt.Errorf("%w: gzip close failed: %v", ErrUnsupportedEncoding, closeErr)
			}
			// Explicitly probe 1 byte past the gzip reader's view so a multi-member stream
			// whose next member starts at maxCompressedBytes+1 can never be silently truncated.
			var probe [1]byte
			_, probeErr := compLimit.Read(probe[:])
			if compLimit.exceeded || errors.Is(probeErr, ErrResponseTooLarge) {
				return nil, ErrResponseTooLarge
			}
			if probeErr != nil && !errors.Is(probeErr, io.EOF) {
				if isTransportOrContextErr(probeErr) {
					return nil, probeErr
				}
				return nil, probeErr
			}
		}

	case "deflate":
		compressed, readErr := readBounded(origBody, maxCompressedBytes)
		if readErr != nil {
			return nil, readErr
		}
		if len(compressed) == 0 {
			decoded = nil
		} else {
			zr, zErr := zlib.NewReader(bytes.NewReader(compressed))
			if zErr == nil {
				decoded, err = readBounded(zr, maxDecompressedBytes)
				closeErr := zr.Close()
				if err != nil {
					if errors.Is(err, ErrResponseTooLarge) {
						return nil, ErrResponseTooLarge
					}
					return nil, fmt.Errorf("%w: deflate decode failed: %v", ErrUnsupportedEncoding, err)
				}
				if closeErr != nil {
					return nil, fmt.Errorf("%w: deflate close failed: %v", ErrUnsupportedEncoding, closeErr)
				}
			} else {
				// Fall back to raw RFC 1951 deflate when no zlib header is present.
				fr := flate.NewReader(bytes.NewReader(compressed))
				decoded, err = readBounded(fr, maxDecompressedBytes)
				closeErr := fr.Close()
				if err != nil {
					if errors.Is(err, ErrResponseTooLarge) {
						return nil, ErrResponseTooLarge
					}
					return nil, fmt.Errorf("%w: raw deflate decode failed: %v", ErrUnsupportedEncoding, err)
				}
				if closeErr != nil {
					return nil, fmt.Errorf("%w: raw deflate close failed: %v", ErrUnsupportedEncoding, closeErr)
				}
			}
		}
	}

	resp.Header.Del("Content-Encoding")
	resp.Uncompressed = true
	return decoded, nil
}

func isTransportOrContextErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var nErr net.Error
	return errors.As(err, &nErr)
}
