package helpers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type voiceTranscript struct {
	Text string `json:"text"`
}

func transcribeVoiceHandler(ctx context.Context, _ *mcp.CallToolRequest, input downloadMediaInput) (*mcp.CallToolResult, voiceTranscript, error) {
	if strings.TrimSpace(input.MessageID) == "" || strings.TrimSpace(input.ChatJid) == "" {
		return ErrResult("message_id and chat_jid are required"), voiceTranscript{}, nil
	}
	dir, err := filepath.Abs("transcription")
	if err != nil {
		return ErrResult("Could not locate the local transcription tools."), voiceTranscript{}, nil
	}
	ffmpeg := filepath.Join(dir, "ffmpeg.exe")
	whisper := filepath.Join(dir, "whisper", "whisper-cli.exe")
	model := filepath.Join(dir, "ggml-small-q5_1.bin")
	for _, file := range []string{ffmpeg, whisper, model} {
		if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
			return ErrResult("Local transcription is not installed. Run Configura Trascrizione.ps1 from the WhatsApp Locale folder."), voiceTranscript{}, nil
		}
	}
	media, err := downloadMedia("transcribe_voice_message", input.MessageID, input.ChatJid)
	if err != nil {
		return ErrResult("Could not download the audio: " + err.Error()), voiceTranscript{}, nil
	}
	if media.MediaType != "audio" {
		return ErrResult("This WhatsApp message is not an audio attachment."), voiceTranscript{}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	text, err := transcribeLocalAudio(ctx, dir, ffmpeg, whisper, model, media.Path)
	if err != nil {
		return ErrResult("Local transcription failed: " + err.Error()), voiceTranscript{}, nil
	}
	return nil, voiceTranscript{Text: text}, nil
}

func transcribeLocalAudio(ctx context.Context, dir, ffmpeg, whisper, model, audio string) (string, error) {
	scratch, err := os.MkdirTemp(dir, "voice-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)

	wav := filepath.Join(scratch, "voice.wav")
	if err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-protocol_whitelist", "file",
		"-i", audio, "-map", "0:a:0", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", wav).Run(); err != nil {
		return "", fmt.Errorf("audio conversion: %w", err)
	}
	output := filepath.Join(scratch, "transcript")
	threads := strconv.Itoa(min(runtime.NumCPU(), 8))
	if err := exec.CommandContext(ctx, whisper, "-m", model, "-f", wav, "-l", "auto", "-ng", "-t", threads,
		"-otxt", "-of", output, "-np").Run(); err != nil {
		return "", fmt.Errorf("Whisper: %w", err)
	}
	data, err := os.ReadFile(output + ".txt")
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", errors.New("no speech was transcribed")
	}
	return text, nil
}
