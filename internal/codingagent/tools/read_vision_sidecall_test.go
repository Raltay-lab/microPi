package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func writeTinyPNG(t *testing.T, dir, name string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadVisionSidecallReturnsTextOnly(t *testing.T) {
	dir := t.TempDir()
	writeTinyPNG(t, dir, "shot.png")

	var gotPath, gotQuestion string
	var gotMIME string
	rt := &ReadTool{
		CWD: dir,
		InspectImage: func(_ context.Context, path string, img ai.ImageContent, question string) (string, error) {
			gotPath, gotMIME, gotQuestion = path, img.MimeType, question
			return "Button is clipped on the right edge.", nil
		},
	}

	raw, err := json.Marshal(map[string]any{"path": "shot.png", "question": "Is the button clipped?"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(context.Background(), "call-1", raw, nil)
	if err != nil || res.IsError {
		t.Fatalf("read failed: err=%v isError=%v text=%q", err, res.IsError, res.Text())
	}
	if len(res.Images()) != 0 {
		t.Fatalf("expected text-only result without ImageContent, got %d images", len(res.Images()))
	}
	if !strings.Contains(res.Text(), "Button is clipped on the right edge.") {
		t.Fatalf("missing vision answer in result: %q", res.Text())
	}
	if gotPath != "shot.png" || gotMIME != "image/png" || gotQuestion != "Is the button clipped?" {
		t.Fatalf("unexpected callback args: path=%q mime=%q question=%q", gotPath, gotMIME, gotQuestion)
	}
	if len(res.StructuredContent) == 0 || res.StructuredContent[0] != '"' {
		t.Fatalf("expected string StructuredContent for text-only sidecall result, got %s", res.StructuredContent)
	}
}

func TestReadVisionSidecallFallbacks(t *testing.T) {
	dir := t.TempDir()
	writeTinyPNG(t, dir, "shot.png")
	raw := json.RawMessage(`{"path":"shot.png","question":"What color is this?"}`)

	t.Run("nil_callback_attaches_image", func(t *testing.T) {
		rt := &ReadTool{CWD: dir}
		res, err := rt.Execute(context.Background(), "call-2", raw, nil)
		if err != nil || res.IsError {
			t.Fatalf("read failed: err=%v isError=%v text=%q", err, res.IsError, res.Text())
		}
		if len(res.Images()) != 1 {
			t.Fatalf("expected fallback image attachment, got %d images", len(res.Images()))
		}
		if !strings.Contains(res.Text(), "Vision sidecall unavailable") {
			t.Fatalf("expected fallback note, got %q", res.Text())
		}
	})

	t.Run("error_callback_attaches_image", func(t *testing.T) {
		rt := &ReadTool{
			CWD: dir,
			InspectImage: func(context.Context, string, ai.ImageContent, string) (string, error) {
				return "", errors.New("active model text-only does not support image input")
			},
		}
		res, err := rt.Execute(context.Background(), "call-3", raw, nil)
		if err != nil || res.IsError {
			t.Fatalf("read failed: err=%v isError=%v text=%q", err, res.IsError, res.Text())
		}
		if len(res.Images()) != 1 {
			t.Fatalf("expected fallback image attachment, got %d images", len(res.Images()))
		}
		if !strings.Contains(res.Text(), "Vision sidecall failed") || !strings.Contains(res.Text(), "does not support image input") {
			t.Fatalf("expected fallback error note, got %q", res.Text())
		}
	})

	t.Run("canceled_context_returns_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		rt := &ReadTool{
			CWD: dir,
			InspectImage: func(context.Context, string, ai.ImageContent, string) (string, error) {
				cancel()
				return "", context.Canceled
			},
		}
		res, err := rt.Execute(ctx, "call-4", raw, nil)
		if err != nil {
			t.Fatalf("unexpected Go error: %v", err)
		}
		if !res.IsError || len(res.Images()) != 0 {
			t.Fatalf("expected aborted error without image, got isError=%v images=%d text=%q", res.IsError, len(res.Images()), res.Text())
		}
	})
}
