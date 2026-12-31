package recording

import (
	"bytes"
	"encoding/binary"
	"mime/multipart"
	"net/textproto"
	"strings"
	"testing"
)

func wavBytes(durationSeconds int) []byte {
	const sampleRate = 8000
	const channels = 1
	const bitsPerSample = 16
	byteRate := sampleRate * channels * bitsPerSample / 8
	dataSize := byteRate * durationSeconds
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(byteRate))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels*bitsPerSample/8))
	_ = binary.Write(buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func audioHeader(name, contentType string) *multipart.FileHeader {
	h := &multipart.FileHeader{Filename: name, Header: make(textproto.MIMEHeader)}
	h.Header.Set("Content-Type", contentType)
	return h
}

func TestValidateUploadAudioFile(t *testing.T) {
	t.Run("valid wav 150s", func(t *testing.T) {
		payload := wavBytes(150)
		got, err := ValidateUploadAudioFile(audioHeader("test.wav", "audio/wav"), payload, 100*1024*1024)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.DurationSeconds != 150 {
			t.Fatalf("duration = %d, want 150", got.DurationSeconds)
		}
		if got.Extension != ".wav" || got.ContentType != "audio/wav" {
			t.Fatalf("unexpected validation: %+v", got)
		}
	})
	t.Run("short wav rejected", func(t *testing.T) {
		_, err := ValidateUploadAudioFile(audioHeader("short.wav", "audio/wav"), wavBytes(60), 100*1024*1024)
		if err == nil || !strings.Contains(err.Error(), "录音时间过短") {
			t.Fatalf("want too-short error, got %v", err)
		}
	})
	t.Run("unsupported extension rejected", func(t *testing.T) {
		_, err := ValidateUploadAudioFile(audioHeader("file.txt", "text/plain"), []byte("hello"), 100*1024*1024)
		if err == nil || !strings.Contains(err.Error(), "仅支持") {
			t.Fatalf("want unsupported-format error, got %v", err)
		}
	})
	t.Run("oversize rejected", func(t *testing.T) {
		_, err := ValidateUploadAudioFile(audioHeader("test.wav", "audio/wav"), wavBytes(150), 1024)
		if err == nil || !strings.Contains(err.Error(), "文件过大") {
			t.Fatalf("want file-too-large error, got %v", err)
		}
	})
	t.Run("fake audio rejected", func(t *testing.T) {
		_, err := ValidateUploadAudioFile(audioHeader("fake.wav", "audio/wav"), []byte("not an audio file at all"), 100*1024*1024)
		if err == nil {
			t.Fatalf("want sniff error")
		}
	})
}
