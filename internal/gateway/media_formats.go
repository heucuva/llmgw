package gateway

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func (p *MediaPolicy) tool(ctx context.Context, name string, data []byte, args ...string) ([]byte, error) {
	tool, ok := p.Tools[name]
	if !ok || verifyRuntimeFile(ctx, tool.Path, tool.SHA256, false) != nil {
		return nil, errMediaTool
	}
	cmd, err := isolatedCommand(ctx, tool.Path, args)
	if err != nil {
		return nil, errMediaTool
	}
	defer os.RemoveAll(cmd.Dir)
	out := &toolOutput{limit: int(p.MaxFileBytes)}
	cmd.Stdout = out
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Run(); err != nil {
		return nil, errMediaType
	}
	if out.truncated {
		return nil, errMediaLimit
	}
	return out.buffer.Bytes(), nil
}

func (p *MediaPolicy) pages(ctx context.Context, kind string, data []byte) ([]string, error) {
	var text string
	switch kind {
	case mediaText:
		text = string(data)
	case mediaPDF:
		if !bytes.HasPrefix(data, []byte("%PDF-")) || !bytes.Contains(data, []byte("%%EOF")) {
			return nil, errMediaType
		}
		raw, err := p.tool(ctx, "pdftotext", data, "-enc", "UTF-8", "-l", strconv.Itoa(p.MaxPages+1), "-", "-")
		if err != nil {
			return nil, err
		}
		text = strings.TrimSuffix(string(raw), "\f")
	case mediaDOCX:
		doc, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, errMediaType
		}
		var file *zip.File
		for _, item := range doc.File {
			if item.Name == "word/document.xml" {
				if file != nil || item.UncompressedSize64 > uint64(p.MaxFileBytes) {
					return nil, errMediaType
				}
				file = item
			}
		}
		if file == nil {
			return nil, errMediaType
		}
		reader, err := file.Open()
		if err != nil {
			return nil, errMediaType
		}
		defer reader.Close()
		decoder := xml.NewDecoder(io.LimitReader(reader, int64(p.MaxFileBytes)+1))
		var out strings.Builder
		document, content := false, false
		for {
			tok, err := decoder.Token()
			if err == io.EOF {
				break
			}
			if err != nil || ctx.Err() != nil {
				return nil, errMediaType
			}
			switch v := tok.(type) {
			case xml.StartElement:
				switch v.Name.Local {
				case "document":
					document = true
				case "t":
					content = true
				case "lastRenderedPageBreak":
					out.WriteByte('\f')
				case "br":
					for _, a := range v.Attr {
						if a.Name.Local == "type" && a.Value == "page" {
							out.WriteByte('\f')
						}
					}
				}
			case xml.EndElement:
				if v.Name.Local == "t" {
					content = false
				}
				if v.Name.Local == "p" {
					out.WriteByte('\n')
				}
			case xml.CharData:
				if content {
					out.Write(v)
				}
			}
		}
		if !document {
			return nil, errMediaType
		}
		text = out.String()
	default:
		return nil, errMediaType
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || strings.TrimSpace(text) == "" {
		return nil, errMediaType
	}
	if strings.Count(text, "\f") >= p.MaxPages {
		return nil, errMediaLimit
	}
	return strings.Split(text, "\f"), nil
}

// Talk's wire format is mono signed 16-bit PCM at 24 kHz.
func waveSamples(data []byte, talk bool) ([]byte, float64, error) {
	le := binary.LittleEndian
	if len(data) < 44 || string(data[:4]) != "RIFF" || int(le.Uint32(data[4:])) != len(data)-8 || string(data[8:12]) != "WAVE" {
		return nil, 0, errMediaType
	}
	var samples []byte
	var rate, align int
	for rest := data[12:]; len(rest) > 0; {
		if len(rest) < 8 {
			return nil, 0, errMediaType
		}
		n := int(le.Uint32(rest[4:]))
		if n < 0 || n > len(rest)-8 || n+n%2 > len(rest)-8 {
			return nil, 0, errMediaType
		}
		part := rest[8 : 8+n]
		switch string(rest[:4]) {
		case "fmt ":
			if rate != 0 || n < 16 || le.Uint16(part) != 1 || le.Uint16(part[14:]) != 16 {
				return nil, 0, errMediaType
			}
			rate = int(le.Uint32(part[4:]))
			align = int(le.Uint16(part[2:])) * 2
			if rate < 8000 || rate > 192000 || align != 2 && align != 4 || int(le.Uint16(part[12:])) != align ||
				int(le.Uint32(part[8:])) != rate*align || talk && (rate != 24000 || align != 2) {
				return nil, 0, errMediaType
			}
		case "data":
			if samples != nil || align == 0 || n == 0 || n%align != 0 {
				return nil, 0, errMediaType
			}
			samples = part
		}
		rest = rest[8+n+n%2:]
	}
	if samples == nil {
		return nil, 0, errMediaType
	}
	return samples, float64(len(samples)) / float64(rate*align), nil
}

func MediaWAV(pcm []byte) []byte {
	data := make([]byte, len(pcm)+44)
	copy(data, "RIFF")
	copy(data[8:], "WAVEfmt ")
	copy(data[36:], "data")
	for pos, n := range map[int]int{4: len(data) - 8, 16: 16, 20: 65537, 24: 24000, 28: 48000, 32: 16<<16 | 2, 40: len(pcm)} {
		binary.LittleEndian.PutUint32(data[pos:], uint32(n))
	}
	copy(data[44:], pcm)
	return data
}

func (p *MediaPolicy) picture(data []byte, kind string) (image.Image, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || kind != "image/"+format || config.Height < 1 || config.Width < 1 || config.Width > p.MaxPixels/config.Height {
		return nil, errMediaType
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errMediaType
	}
	return img, nil
}

func (p *MediaPolicy) inspect(ctx context.Context, kind string, data []byte) (float64, error) {
	if len(data) == 0 || len(data) > int(p.MaxFileBytes) {
		return 0, errMediaLimit
	}
	var duration float64
	switch kind {
	case mediaText, mediaDOCX, mediaPDF:
		_, err := p.pages(ctx, kind, data)
		return 0, err
	case mediaJPEG, mediaPNG:
		_, err := p.picture(data, kind)
		return 0, err
	case mediaWAV:
		_, seconds, err := waveSamples(data, false)
		if err != nil {
			return 0, err
		}
		duration = seconds
	case "audio/mpeg", "audio/ogg", "video/webm", mediaMP4:
		format := mediaDemuxer(kind)
		if kind == mediaMP4 && (len(data) < 12 || string(data[4:8]) != "ftyp") {
			return 0, errMediaType
		}
		result, err := p.tool(ctx, "ffprobe", data, "-v", "error", "-protocol_whitelist", "pipe", "-f", format, "-show_entries", "format=duration:stream=codec_type,width,height,duration", "-of", "json", "pipe:0")
		if err != nil {
			return 0, err
		}
		var probe struct {
			Streams []struct {
				Kind          string `json:"codec_type"`
				Width, Height int
				Duration      string
			}
			Format struct{ Duration string }
		}
		if json.Unmarshal(result, &probe) != nil {
			return 0, errMediaType
		}
		duration, _ = strconv.ParseFloat(probe.Format.Duration, 64)
		audio, video := false, false
		for _, stream := range probe.Streams {
			if stream.Kind == "audio" {
				audio = true
			}
			if stream.Kind == "video" {
				video = true
				if stream.Height < 1 || stream.Width < 1 || stream.Width > p.MaxPixels/stream.Height {
					return 0, errMediaType
				}
			}
			if d, err := strconv.ParseFloat(stream.Duration, 64); err == nil {
				duration = max(duration, d)
			}
		}
		if video != strings.HasPrefix(kind, "video/") || !audio && !video || math.IsNaN(duration) {
			return 0, errMediaType
		}

		// A piped MP3, Ogg or fragmented movie may omit container duration.
		// Decode to a null sink and count time, never a caller-named output.
		limit := time.Duration(p.MaxDuration).Seconds()
		if duration > limit {
			return 0, errMediaLimit
		}

		progress, err := p.tool(ctx, "ffmpeg", data, "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "pipe", "-f", format,
			"-threads", "1", "-i", "pipe:0", "-t", strconv.FormatFloat(limit+1, 'f', 3, 64), "-progress", "pipe:1", "-f", "null", "-")
		if err != nil {
			return 0, err
		}
		var decoded int64
		for line := range strings.SplitSeq(string(progress), "\n") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "out_time_ms="); ok {
				if n, err := strconv.ParseInt(value, 10, 64); err == nil {
					decoded = max(decoded, n)
				}
			}
		}
		// FFmpeg's historical out_time_ms is in microseconds.
		if decoded <= 0 {
			return 0, errMediaType
		}
		duration = max(duration, float64(decoded)/1e6)
	default:
		return 0, errMediaType
	}
	if duration > time.Duration(p.MaxDuration).Seconds() {
		return 0, errMediaLimit
	}
	return duration, nil
}

func mediaDemuxer(kind string) string {
	return map[string]string{mediaMP4: "mov", "video/webm": "matroska", "audio/ogg": "ogg", "audio/mpeg": "mp3", mediaWAV: "wav"}[kind]
}

func (p *MediaPolicy) convert(ctx context.Context, file *storedMedia, target string) ([]byte, error) {
	kind := file.Info.Type
	if kind == mediaPNG || kind == mediaJPEG {
		img, err := p.picture(file.Data, kind)
		if err != nil {
			return nil, err
		}
		out := &toolOutput{limit: int(p.MaxFileBytes)}
		switch target {
		case mediaPNG:
			err = png.Encode(out, img)
		case mediaJPEG:
			err = jpeg.Encode(out, img, nil)
		default:
			return nil, errMediaType
		}
		if err != nil || out.truncated {
			return nil, errMediaLimit
		}
		return out.buffer.Bytes(), nil
	}
	format := mediaDemuxer(kind)
	if format == "" {
		return nil, errMediaType
	}
	args := []string{"-nostdin", "-v", "error", "-protocol_whitelist", "pipe", "-f", format, "-i", "pipe:0", "-map_metadata", "-1", "-threads", "1"}
	switch target {
	case mediaWAV:
		args = append(args, "-vn", "-ar", "24000", "-ac", "1", "-f", "s16le", "pipe:1")
	case mediaPNG:
		args = append(args, "-frames:v", "1", "-f", "image2pipe", "-vcodec", "png", "pipe:1")
	default:
		return nil, errMediaType
	}
	data, err := p.tool(ctx, "ffmpeg", file.Data, args...)
	if err != nil {
		return nil, err
	}
	if target == mediaWAV {
		return MediaWAV(data), nil
	}
	return data, nil
}
