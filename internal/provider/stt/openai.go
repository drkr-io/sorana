// Package stt holds the speech-to-text adapters.
package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/provider/langtag"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

const providerOpenAI = "openai"

// OpenAIOptions configures an OpenAI-compatible transcription adapter.
type OpenAIOptions struct {
	// BaseURL is the API root, such as "https://api.openai.com/v1".
	BaseURL string
	Model   string
	// Language is an optional ISO-639-1 hint, such as "en", for Sessions
	// without a language hint of their own (provider.LanguageHint);
	// empty lets the server detect it.
	Language string
	// APIKey is sent as a bearer token; empty sends none.
	APIKey string
	// Client defaults to http.DefaultClient. Timeouts belong to the
	// caller's context.
	Client *http.Client
}

// OpenAI transcribes through an OpenAI-compatible /audio/transcriptions
// endpoint, which also covers OpenRouter and self-hosted servers such as
// Speaches. Each segment is one multipart request carrying a 16 kHz mono
// WAV file and the earlier text as its prompt.
type OpenAI struct {
	o OpenAIOptions
}

// NewOpenAI returns an OpenAI-compatible adapter.
func NewOpenAI(o OpenAIOptions) (*OpenAI, error) {
	if o.BaseURL == "" || o.Model == "" {
		return nil, errors.New("stt: base URL and model are required")
	}
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	o.BaseURL = strings.TrimSuffix(o.BaseURL, "/")
	return &OpenAI{o: o}, nil
}

// maxResponse bounds the transcription response body.
const maxResponse = 1 << 20

// Transcribe sends one segment and returns its text.
func (a *OpenAI) Transcribe(ctx context.Context, req transcribe.BatchRequest) (string, error) {
	lang := langtag.Primary(provider.LanguageHintOf(ctx).Get())
	if lang == "" {
		lang = a.o.Language
	}
	body, ctype, err := a.form(req, lang)
	if err != nil {
		return "", err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, a.o.BaseURL+"/audio/transcriptions", body)
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", ctype)
	hr.Header.Set("Accept", "application/json")
	if a.o.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+a.o.APIKey)
	}
	resp, err := a.o.Client.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &perr.Error{Kind: perr.ASR, Provider: providerOpenAI, Class: perr.Transient, Err: perr.StripURL(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return "", perr.StatusError(perr.ASR, providerOpenAI, resp)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &perr.Error{Kind: perr.ASR, Provider: providerOpenAI, Class: perr.Transient, Err: perr.StripURL(err)}
	}
	var out struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(b, &out) != nil || out.Text == nil {
		return "", &perr.Error{Kind: perr.ASR, Provider: providerOpenAI, Class: perr.Protocol, Status: resp.StatusCode,
			Err: errors.New("malformed transcription response")}
	}
	return strings.TrimSpace(*out.Text), nil
}

// form builds the multipart request body, with lang as the language
// hint if set.
func (a *OpenAI) form(req transcribe.BatchRequest, lang string) (io.Reader, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fields := [][2]string{{"model", a.o.Model}, {"response_format", "json"}}
	if lang != "" {
		fields = append(fields, [2]string{"language", lang})
	}
	if req.Prompt != "" {
		fields = append(fields, [2]string{"prompt", req.Prompt})
	}
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return nil, "", err
		}
	}
	fw, err := w.CreateFormFile("file", "segment.wav")
	if err != nil {
		return nil, "", err
	}
	if err := writeWAV(fw, req.PCM); err != nil {
		return nil, "", err
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return &buf, w.FormDataContentType(), nil
}

// writeWAV writes pcm as a 16 kHz mono 16-bit PCM WAV file.
func writeWAV(w io.Writer, pcm []int16) error {
	const (
		channels = 1
		bits     = 16
	)
	data := uint32(len(pcm) * 2)
	hdr := struct {
		Riff       [4]byte
		Size       uint32
		Wave       [4]byte
		Fmt        [4]byte
		FmtSize    uint32
		Format     uint16
		Channels   uint16
		Rate       uint32
		ByteRate   uint32
		BlockAlign uint16
		Bits       uint16
		Data       [4]byte
		DataSize   uint32
	}{
		Riff: [4]byte{'R', 'I', 'F', 'F'}, Size: 36 + data, Wave: [4]byte{'W', 'A', 'V', 'E'},
		Fmt: [4]byte{'f', 'm', 't', ' '}, FmtSize: 16, Format: 1, Channels: channels,
		Rate: audio.InRate, ByteRate: audio.InRate * channels * bits / 8, BlockAlign: channels * bits / 8, Bits: bits,
		Data: [4]byte{'d', 'a', 't', 'a'}, DataSize: data,
	}
	if err := binary.Write(w, binary.LittleEndian, hdr); err != nil {
		return err
	}
	return binary.Write(w, binary.LittleEndian, pcm)
}
