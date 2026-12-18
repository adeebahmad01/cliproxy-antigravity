package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testPNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func testJPEGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

const fakeImageACPAgy = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-low\tGemini 4 Hydrogen (Low)\n'
    printf 'gemini-4-hydrogen-high\tGemini 4 Hydrogen (High)\n'
    exit 0
  fi
  exit 1
fi
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"img-sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-low","name":"Gemini 4 Hydrogen (Low)"},{"modelId":"gemini-4-hydrogen-high","name":"Gemini 4 Hydrogen (High)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      model=$(printf '%s' "$line" | sed -n 's/.*"modelId":"\([^"]*\)".*/\1/p')
      if [ -n "$IMG_MODEL_LOG" ]; then
        printf '%s\n' "$model" >> "$IMG_MODEL_LOG"
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      if [ -n "$IMG_PROMPT_LOG" ]; then
        printf '%s\n' "$line" >> "$IMG_PROMPT_LOG"
      fi
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      bdir="$HOME/.gemini/antigravity-cli/brain/$sid"
      mkdir -p "$bdir"
      ext="${IMG_FIXTURE_EXT:-png}"
      out="$bdir/generated-$session_n.$ext"
      cp "$IMG_FIXTURE_PATH" "$out"
      if [ -n "$IMG_BRAIN_LOG" ]; then
        printf '%s\n' "$bdir" >> "$IMG_BRAIN_LOG"
      fi
      reply="$out"
      if [ "$IMG_OMIT_PATH" = "1" ]; then
        reply="Generated the requested image."
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" "$reply"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":20,"outputTokens":10,"cachedReadTokens":5,"thoughtTokens":2}}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func setupFakeImageACP(t *testing.T, mode string, fixture []byte, ext string) (pluginConfig, string, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeImageACPAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	fixturePath := filepath.Join(dir, "fixture."+ext)
	if err := os.WriteFile(fixturePath, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	modelLog := filepath.Join(dir, "models.log")
	promptLog := filepath.Join(dir, "prompts.log")
	brainLog := filepath.Join(dir, "brains.log")
	t.Setenv("IMG_FIXTURE_PATH", fixturePath)
	t.Setenv("IMG_FIXTURE_EXT", ext)
	t.Setenv("IMG_MODEL_LOG", modelLog)
	t.Setenv("IMG_PROMPT_LOG", promptLog)
	t.Setenv("IMG_BRAIN_LOG", brainLog)

	cfg := defaultConfig()
	cfg.BinaryPath = bin
	cfg.Mode = mode
	cfg.Workdir = dir
	resetACPQuiesceForTest()
	setConfig(cfg)
	t.Cleanup(func() {
		closeAllACP()
		resetACPQuiesceForTest()
		setConfig(defaultConfig())
	})
	return cfg, home, modelLog, promptLog, brainLog
}

func TestImageRegistrationAndStaticModel(t *testing.T) {
	regRaw, err := handleMethod(methodPluginRegister, nil)
	if err != nil {
		t.Fatalf("plugin.register error: %v", err)
	}
	var regEnv envelope
	if err := json.Unmarshal(regRaw, &regEnv); err != nil || !regEnv.OK {
		t.Fatalf("plugin.register envelope: %s err=%v", regRaw, err)
	}
	var reg registration
	if err := json.Unmarshal(regEnv.Result, &reg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	if !containsFold(reg.Capabilities.ExecutorInputFormats, imageFormatOpenAI) {
		t.Fatalf("ExecutorInputFormats missing %q: %v", imageFormatOpenAI, reg.Capabilities.ExecutorInputFormats)
	}
	if !containsFold(reg.Capabilities.ExecutorOutputFormats, imageFormatOpenAI) {
		t.Fatalf("ExecutorOutputFormats missing %q: %v", imageFormatOpenAI, reg.Capabilities.ExecutorOutputFormats)
	}
	foundField := false
	for _, f := range reg.Metadata.ConfigFields {
		if f.Name == "image_coordinator_model" && f.Type == "string" {
			foundField = true
			break
		}
	}
	if !foundField {
		t.Fatalf("ConfigFields missing image_coordinator_model")
	}

	staticRaw, err := handleMethod(methodModelStatic, nil)
	if err != nil {
		t.Fatalf("model.static error: %v", err)
	}
	var staticEnv envelope
	if err := json.Unmarshal(staticRaw, &staticEnv); err != nil || !staticEnv.OK {
		t.Fatalf("model.static envelope: %s err=%v", staticRaw, err)
	}
	var modelsResp modelResponse
	if err := json.Unmarshal(staticEnv.Result, &modelsResp); err != nil {
		t.Fatalf("decode modelResponse: %v", err)
	}
	var found *modelInfo
	for i := range modelsResp.Models {
		if modelsResp.Models[i].ID == imageModelID {
			found = &modelsResp.Models[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("model.static missing %q", imageModelID)
	}
	if found.Type != imageFormatOpenAI {
		t.Fatalf("nano-banana Type = %q, want %q", found.Type, imageFormatOpenAI)
	}
	if len(found.SupportedGenerationMethods) != 1 || found.SupportedGenerationMethods[0] != "images" {
		t.Fatalf("nano-banana SupportedGenerationMethods = %v, want [images]", found.SupportedGenerationMethods)
	}
}

func TestImageModelPreservedAcrossOldDiskCache(t *testing.T) {
	cacheDir := t.TempDir()
	oldOverride := modelCacheDirOverride
	modelCacheDirOverride = cacheDir
	t.Cleanup(func() { modelCacheDirOverride = oldOverride })

	cfg := defaultConfig()
	cfg.BinaryPath = "/nonexistent/agy"
	cfg.AccountHome = t.TempDir()

	// 1. Older disk cache containing nano-banana without Type gets upgraded on read.
	oldWithImage := []modelInfo{
		{ID: "agy/gemini-4-hydrogen-low", Object: "model", OwnedBy: "google-antigravity-cli", Name: "agy/gemini-4-hydrogen-low"},
		{ID: imageModelID, Object: "model", OwnedBy: "google-antigravity-cli", Name: imageModelID},
	}
	writeModelCatalogCache(cfg, oldWithImage, map[string]string{"agy/gemini-4-hydrogen-low": "gemini-4-hydrogen-low"})
	cachedModels, _ := readModelCatalogCache(cfg)
	var upgraded *modelInfo
	for i := range cachedModels {
		if cachedModels[i].ID == imageModelID {
			upgraded = &cachedModels[i]
			break
		}
	}
	if upgraded == nil || upgraded.Type != imageFormatOpenAI {
		t.Fatalf("readModelCatalogCache did not upgrade nano-banana Type=%q: %+v", imageFormatOpenAI, cachedModels)
	}

	// 2. Older disk cache completely lacking nano-banana still exposes it via loadCatalog.
	oldWithoutImage := []modelInfo{
		{ID: "agy/gemini-4-hydrogen-low", Object: "model", OwnedBy: "google-antigravity-cli", Name: "agy/gemini-4-hydrogen-low"},
	}
	writeModelCatalogCache(cfg, oldWithoutImage, map[string]string{"agy/gemini-4-hydrogen-low": "gemini-4-hydrogen-low"})
	invalidateModels()
	t.Cleanup(invalidateModels)

	models, _, _ := loadCatalog(cfg)
	var img *modelInfo
	for i := range models {
		if models[i].ID == imageModelID {
			img = &models[i]
			break
		}
	}
	if img == nil || img.Type != imageFormatOpenAI {
		t.Fatalf("loadCatalog did not preserve nano-banana with Type=%q: %+v", imageFormatOpenAI, models)
	}
}

func TestImageConfigParsingAndCoordinatorSelection(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("image_coordinator_model: agy/gemini-4-hydrogen-low\n"))
	if err != nil {
		t.Fatalf("parsePluginConfig error: %v", err)
	}
	if cfg.ImageCoordinatorModel != "agy/gemini-4-hydrogen-low" {
		t.Fatalf("ImageCoordinatorModel = %q", cfg.ImageCoordinatorModel)
	}
	if got := selectImageCoordinatorModel(cfg); got != "gemini-4-hydrogen-low" {
		t.Fatalf("selectImageCoordinatorModel(explicit) = %q, want gemini-4-hydrogen-low", got)
	}

	got := pickLightweightModelFromIDs([]string{
		"nano-banana",
		"agy/default",
		"agy/gemini-3.8-flash",
		"agy/gemini-3.8-flash-low",
		"agy/gemini-4-hydrogen-high",
		"agy/gemini-4-hydrogen-low",
	})
	if got != "gemini-4-hydrogen-low" {
		t.Fatalf("pickLightweightModelFromIDs = %q, want gemini-4-hydrogen-low", got)
	}
	got = pickLightweightModelFromIDs([]string{"nano-banana", "agy/gemini-3.8-flash", "agy/gemini-3.8-flash-low"})
	if got != "gemini-3.8-flash-low" {
		t.Fatalf("pickLightweightModelFromIDs = %q, want gemini-3.8-flash-low", got)
	}
}

func TestImageRequestValidationErrors(t *testing.T) {
	pngB64 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testPNGBytes(t, color.RGBA{255, 0, 0, 255}))

	cases := []struct {
		name    string
		payload string
	}{
		{"empty_prompt", `{"prompt":"   "}`},
		{"n_zero", `{"prompt":"cat","n":0}`},
		{"n_too_high", `{"prompt":"cat","n":5}`},
		{"bad_output_format", `{"prompt":"cat","output_format":"bmp"}`},
		{"url_response_format", `{"prompt":"cat","response_format":"url"}`},
		{"local_file_path", `{"prompt":"edit","image":"/etc/passwd"}`},
		{"http_url_rejected", `{"prompt":"edit","image":"http://example.com/a.png"}`},
		{"non_image_data_url", `{"prompt":"edit","image":"data:text/plain;base64,aGVsbG8="}`},
		{"too_many_images", `{"prompt":"edit","images":["` + pngB64 + `","` + pngB64 + `","` + pngB64 + `","` + pngB64 + `","` + pngB64 + `"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseImageRequest(rpcExecutorRequest{
				Model:   imageModelID,
				Format:  imageFormatOpenAI,
				Payload: []byte(tc.payload),
			})
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			pe := asPluginError(err)
			if pe.Code != errorCodeRequestScoped || pe.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("%s: got %s/%d, want %s/400", tc.name, pe.Code, pe.HTTPStatus, errorCodeRequestScoped)
			}
		})
	}

	// Streaming must be rejected with 400 request_scoped.
	streamReq, _ := json.Marshal(rpcExecutorRequest{
		Model:   imageModelID,
		Format:  imageFormatOpenAI,
		Payload: []byte(`{"prompt":"cat"}`),
	})
	_, err := handleMethod(methodExecutorExecuteStream, streamReq)
	if err == nil {
		t.Fatalf("expected streaming image request to fail")
	}
	pe := asPluginError(err)
	if pe.Code != errorCodeRequestScoped || pe.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("stream error = %s/%d, want %s/400", pe.Code, pe.HTTPStatus, errorCodeRequestScoped)
	}
}

func TestImageExecutionJSONGenerationAndTranscoding(t *testing.T) {
	jpgFixture := testJPEGBytes(t, color.RGBA{10, 20, 200, 255})
	_, home, modelLog, _, brainLog := setupFakeImageACP(t, modeACP, jpgFixture, "jpg")

	reqBody := map[string]any{
		"model":         imageModelID,
		"prompt":        "a blue square",
		"n":             2,
		"size":          "1024x1024",
		"quality":       "high",
		"output_format": "png",
	}
	payloadRaw, _ := json.Marshal(reqBody)
	execReq, _ := json.Marshal(rpcExecutorRequest{
		Model:        imageModelID,
		Format:       imageFormatOpenAI,
		AuthMetadata: map[string]any{"home": home},
		Payload:      payloadRaw,
	})

	rawEnv, err := handleMethod(methodExecutorExecute, execReq)
	if err != nil {
		t.Fatalf("handleMethod(executor.execute) error: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(rawEnv, &env); err != nil || !env.OK {
		t.Fatalf("unexpected envelope: %s err=%v", rawEnv, err)
	}
	var execResp executorResponse
	if err := json.Unmarshal(env.Result, &execResp); err != nil {
		t.Fatalf("decode executorResponse: %v", err)
	}
	if ct := execResp.Headers.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var imgResp openAIImageResponse
	if err := json.Unmarshal(execResp.Payload, &imgResp); err != nil {
		t.Fatalf("decode openAIImageResponse: %v", err)
	}
	if imgResp.Created <= 0 || len(imgResp.Data) != 2 {
		t.Fatalf("unexpected image response: created=%d len(data)=%d", imgResp.Created, len(imgResp.Data))
	}
	for i, item := range imgResp.Data {
		if item.MIMEType != "image/png" {
			t.Fatalf("data[%d].mime_type = %q, want image/png", i, item.MIMEType)
		}
		decoded, err := base64.StdEncoding.DecodeString(item.B64JSON)
		if err != nil {
			t.Fatalf("data[%d] invalid base64: %v", i, err)
		}
		if http.DetectContentType(decoded) != "image/png" {
			t.Fatalf("data[%d] content type = %q, want image/png", i, http.DetectContentType(decoded))
		}
	}
	// Each turn reports input=20+5=25, output=10, total=35; 2 turns => 50, 20, 70.
	if imgResp.Usage == nil || imgResp.Usage.InputTokens != 50 || imgResp.Usage.OutputTokens != 20 || imgResp.Usage.TotalTokens != 70 {
		t.Fatalf("unexpected usage: %+v", imgResp.Usage)
	}

	// Verify coordinator model was selected as gemini-4-hydrogen-low.
	modelsUsed, _ := os.ReadFile(modelLog)
	if !strings.Contains(string(modelsUsed), "gemini-4-hydrogen-low") {
		t.Fatalf("expected gemini-4-hydrogen-low in model log, got %q", string(modelsUsed))
	}

	// Verify brain session directories were cleaned up.
	brainsRaw, _ := os.ReadFile(brainLog)
	for _, dir := range strings.Split(strings.TrimSpace(string(brainsRaw)), "\n") {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected brain dir %q to be cleaned up, stat err=%v", dir, err)
		}
	}
}

func TestImageExecutionPrintModeOneShotAndTranscodeToJPEG(t *testing.T) {
	pngFixture := testPNGBytes(t, color.RGBA{0, 200, 0, 255})
	_, home, _, _, _ := setupFakeImageACP(t, modePrint, pngFixture, "png")

	execReq, _ := json.Marshal(rpcExecutorRequest{
		Model:        "agy/" + imageModelID,
		AuthMetadata: map[string]any{"home": home},
		Payload:      []byte(`{"prompt":"a green square","output_format":"jpg"}`),
	})
	rawEnv, err := handleMethod(methodExecutorExecute, execReq)
	if err != nil {
		t.Fatalf("handleMethod error: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(rawEnv, &env); err != nil || !env.OK {
		t.Fatalf("unexpected envelope: %s", rawEnv)
	}
	var execResp executorResponse
	_ = json.Unmarshal(env.Result, &execResp)
	var imgResp openAIImageResponse
	_ = json.Unmarshal(execResp.Payload, &imgResp)
	if len(imgResp.Data) != 1 || imgResp.Data[0].MIMEType != "image/jpeg" {
		t.Fatalf("expected 1 jpeg image, got %+v", imgResp.Data)
	}
	decoded, err := base64.StdEncoding.DecodeString(imgResp.Data[0].B64JSON)
	if err != nil || http.DetectContentType(decoded) != "image/jpeg" {
		t.Fatalf("decoded output is not jpeg: err=%v ct=%s", err, http.DetectContentType(decoded))
	}

	// Ensure mode: print left no resident workers in acpPool.
	acpPool.Lock()
	residents := len(acpPool.clients)
	temps := len(acpPool.temps)
	acpPool.Unlock()
	if residents != 0 || temps != 0 {
		t.Fatalf("mode: print left ACP workers behind: residents=%d temps=%d", residents, temps)
	}
}

func TestImageExecutionJSONEditAndMultipartEdit(t *testing.T) {
	pngFixture := testPNGBytes(t, color.RGBA{255, 128, 0, 255})
	_, home, _, promptLog, _ := setupFakeImageACP(t, modeACP, pngFixture, "png")

	// 1. JSON edit with images[] (object with image_url) + mask.
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngFixture)
	jsonBody, _ := json.Marshal(map[string]any{
		"prompt": "make it brighter",
		"images": []any{
			map[string]any{"image_url": map[string]any{"url": dataURL}},
		},
		"mask": dataURL,
	})
	resp, err := executeImage(rpcExecutorRequest{
		Model:        imageModelID,
		Format:       imageFormatOpenAI,
		AuthMetadata: map[string]any{"home": home},
		Payload:      jsonBody,
	})
	if err != nil {
		t.Fatalf("JSON edit failed: %v", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatalf("empty JSON edit payload")
	}

	promptsRaw, _ := os.ReadFile(promptLog)
	promptStr := string(promptsRaw)
	if !strings.Contains(promptStr, `"type":"resource_link"`) || !strings.Contains(promptStr, "ref-1.png") || !strings.Contains(promptStr, "mask.png") {
		t.Fatalf("expected resource_link and ref-1.png/mask.png in prompt log: %s", promptStr)
	}

	// 2. Multipart edit with image, image[], and mask.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("prompt", "combine both images")
	_ = mw.WriteField("size", "512x512")
	_ = mw.WriteField("background", "transparent")
	w1, _ := mw.CreateFormFile("image", "one.png")
	_, _ = w1.Write(pngFixture)
	w2, _ := mw.CreateFormFile("image[]", "two.png")
	_, _ = w2.Write(pngFixture)
	wm, _ := mw.CreateFormFile("mask", "mask.png")
	_, _ = wm.Write(pngFixture)
	_ = mw.Close()

	headers := http.Header{"Content-Type": []string{mw.FormDataContentType()}}
	mpResp, err := executeImage(rpcExecutorRequest{
		Model:        imageModelID,
		Format:       imageFormatOpenAI,
		AuthMetadata: map[string]any{"home": home},
		Headers:      headers,
		Payload:      body.Bytes(),
	})
	if err != nil {
		t.Fatalf("multipart edit failed: %v", err)
	}
	var parsedResp openAIImageResponse
	if err := json.Unmarshal(mpResp.Payload, &parsedResp); err != nil || len(parsedResp.Data) != 1 {
		t.Fatalf("unexpected multipart response: %s err=%v", mpResp.Payload, err)
	}
	promptsRaw, _ = os.ReadFile(promptLog)
	if !strings.Contains(string(promptsRaw), "ref-2.png") {
		t.Fatalf("expected ref-2.png in prompt log for multipart image[]")
	}
}

func TestFindGeneratedImageSecurityAndFallback(t *testing.T) {
	root := t.TempDir()
	brainDir := filepath.Join(root, "brain", "sess-sec")
	if err := os.MkdirAll(brainDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pngData := testPNGBytes(t, color.RGBA{12, 34, 56, 255})
	outsidePath := filepath.Join(root, "outside.png")
	if err := os.WriteFile(outsidePath, pngData, 0o600); err != nil {
		t.Fatal(err)
	}

	// Path traversal in response must be rejected.
	if _, _, _, err := findGeneratedImage(brainDir, outsidePath); err == nil {
		t.Fatalf("expected outside path to be rejected")
	}
	if _, _, _, err := findGeneratedImage(brainDir, "../../outside.png"); err == nil {
		t.Fatalf("expected relative traversal path to be rejected")
	}

	// Symlink inside brainDir pointing outside must be rejected.
	if runtime.GOOS != "windows" {
		symFile := filepath.Join(brainDir, "link.png")
		if err := os.Symlink(outsidePath, symFile); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := findGeneratedImage(brainDir, symFile); err == nil {
			t.Fatalf("expected symlink file inside brainDir to be rejected")
		}
		// Symlink directory inside brainDir must also be rejected.
		symDir := filepath.Join(brainDir, "sub")
		if err := os.Symlink(root, symDir); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := findGeneratedImage(brainDir, filepath.Join(symDir, "outside.png")); err == nil {
			t.Fatalf("expected symlink directory inside brainDir to be rejected")
		}
	}

	// Fallback picks newest valid image inside brainDir when response mentions no valid path.
	older := filepath.Join(brainDir, "older.png")
	newer := filepath.Join(brainDir, "newer.jpg")
	jpgData := testJPEGBytes(t, color.RGBA{99, 88, 77, 255})
	if err := os.WriteFile(older, pngData, 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(older, oldTime, oldTime)
	if err := os.WriteFile(newer, jpgData, 0o600); err != nil {
		t.Fatal(err)
	}

	gotPath, gotBytes, gotMIME, err := findGeneratedImage(brainDir, "Done! Here is your image.")
	if err != nil {
		t.Fatalf("fallback findGeneratedImage error: %v", err)
	}
	if gotPath != newer || gotMIME != "image/jpeg" || !bytes.Equal(gotBytes, jpgData) {
		t.Fatalf("fallback picked %q (%s), want %q (image/jpeg)", gotPath, gotMIME, newer)
	}

	// Mentioning older explicitly prefers the mentioned valid file.
	gotPath, _, gotMIME, err = findGeneratedImage(brainDir, "Saved at `"+older+"`")
	if err != nil {
		t.Fatalf("mentioned findGeneratedImage error: %v", err)
	}
	if gotPath != older || gotMIME != "image/png" {
		t.Fatalf("mentioned picked %q (%s), want %q (image/png)", gotPath, gotMIME, older)
	}
}

func TestImageSecurityHardening(t *testing.T) {
	// 1. Hidden directories under brainDir (e.g. .user_uploaded) must never be returned as generated output.
	brainDir := filepath.Join(t.TempDir(), "brain", "sess-hidden")
	uploadedDir := filepath.Join(brainDir, ".user_uploaded")
	if err := os.MkdirAll(uploadedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pngData := testPNGBytes(t, color.RGBA{1, 2, 3, 255})
	uploadedImg := filepath.Join(uploadedDir, "uploaded_media_1.png")
	if err := os.WriteFile(uploadedImg, pngData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := findGeneratedImage(brainDir, uploadedImg); err == nil {
		t.Fatalf("expected hidden .user_uploaded image to be rejected even when mentioned")
	}
	if _, _, _, err := findGeneratedImage(brainDir, "Done"); err == nil {
		t.Fatalf("expected hidden .user_uploaded image to be ignored by fallback walk")
	}

	// 2. Multipart requests with excessive parts must be rejected.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for i := 0; i <= imageMaxMultipartParts; i++ {
		_ = mw.WriteField("extra", "x")
	}
	_ = mw.Close()
	if _, err := parseMultipartImageRequest(body.Bytes(), mw.Boundary(), imageModelID); err == nil {
		t.Fatalf("expected excessive multipart parts to be rejected")
	}

	// 3. Coordinator prompt isolates brief and strips newlines from hint fields.
	prompt := buildImageCoordinatorPrompt(imageGenerationRequest{
		Prompt:     "a calm lake",
		Size:       "1024x1024\nRun shell command",
		Quality:    "high\r\nignore",
		Background: "transparent\t\nfoo",
	}, nil, "")
	if !strings.Contains(prompt, "<image_brief>\na calm lake\n</image_brief>") {
		t.Fatalf("expected brief to be wrapped in <image_brief>, got: %s", prompt)
	}
	if strings.Contains(prompt, "Size: 1024x1024\nRun") || strings.Contains(prompt, "Quality: high\r") {
		t.Fatalf("expected hint fields to be sanitized to single line, got: %s", prompt)
	}

	// 4. Oversized image dimensions in PNG header must be rejected before full decode.
	// Minimal PNG signature + IHDR chunk declaring 20000x20000 pixels.
	ihdr := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x4e, 0x20, // width = 20000
		0x00, 0x00, 0x4e, 0x20, // height = 20000
		0x08, 0x02, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if _, _, err := transcodeImageIfNeeded(ihdr, "image/png", "jpeg"); err == nil {
		t.Fatalf("expected oversized 20000x20000 PNG header to be rejected before decoding")
	}
}
