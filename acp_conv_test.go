package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestACPChunks_SingleMessage(t *testing.T) {
	// Small prompt with single message should use single chunk.
	acpMaxChunkBytesOverride = 1000
	defer func() { acpMaxChunkBytesOverride = 0 }()

	req := chatCompletionRequest{
		Messages: []chatMessage{
			{Role: "user", Content: json.RawMessage(`"Hello"` )},
		},
		Tools: nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	// Verify the chunk contains the message.
	chunkText := ""
	for _, b := range chunks[0] {
		if t, ok := b["text"].(string); ok {
			chunkText += t
		}
	}
	if !strings.Contains(chunkText, "Hello") {
		t.Errorf("chunk missing user message: %s", chunkText)
	}
	if strings.Contains(chunkText, "HISTORY REPLAY PART") {
		t.Errorf("single chunk should not have replay marker: %s", chunkText)
	}
}

func TestACPChunks_SmallMultiMessage(t *testing.T) {
	// Small multi-message prompt should use single chunk.
	acpMaxChunkBytesOverride = 10000
	defer func() { acpMaxChunkBytesOverride = 0 }()

	req := chatCompletionRequest{
		Messages: []chatMessage{
			{Role: "user", Content: json.RawMessage(`"First"` )},
			{Role: "assistant", Content: json.RawMessage(`"Reply"` )},
			{Role: "user", Content: json.RawMessage(`"Second"` )},
		},
		Tools: nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk for small prompt, got %d", len(chunks))
	}
}

func TestACPChunks_LargeHistorySplits(t *testing.T) {
	// Large history should split into multiple chunks.
	// headerText is ~480 bytes, so use 1200 to allow header + several messages per chunk.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// Create many messages to exceed chunk size.
	var messages []chatMessage
	for i := 0; i < 10; i++ {
		messages = append(messages, chatMessage{
			Role:    "user",
			Content: json.RawMessage(`"` + strings.Repeat("x", 50) + `"`),
		})
		messages = append(messages, chatMessage{
			Role:    "assistant",
			Content: json.RawMessage(`"` + strings.Repeat("y", 50) + `"`),
		})
	}
	// Final user message (the tail)
	messages = append(messages, chatMessage{
		Role:    "user",
		Content: json.RawMessage(`"LATEST USER MESSAGE"`),
	})

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for large history, got %d", len(chunks))
	}

	// Verify each chunk is within size limit (approximately).
	for i, chunk := range chunks {
		size := 0
		for _, b := range chunk {
			if t, ok := b["text"].(string); ok {
				size += len(t)
			}
		}
		if size > acpMaxChunkBytesOverride+200 { // Allow some overhead for markers
			t.Errorf("chunk %d exceeds maxBytes: %d > %d", i, size, acpMaxChunkBytesOverride+200)
		}
	}

	// Verify final chunk contains the latest user message.
	finalChunkText := ""
	for _, b := range chunks[len(chunks)-1] {
		if t, ok := b["text"].(string); ok {
			finalChunkText += t
		}
	}
	if !strings.Contains(finalChunkText, "LATEST USER MESSAGE") {
		t.Errorf("final chunk missing latest user message: %s", finalChunkText)
	}

	// Verify intermediate chunks have replay markers.
	for i := 0; i < len(chunks)-1; i++ {
		chunkText := ""
		for _, b := range chunks[i] {
			if t, ok := b["text"].(string); ok {
				chunkText += t
			}
		}
		if !strings.Contains(chunkText, "HISTORY REPLAY PART") {
			t.Errorf("chunk %d missing replay marker", i)
		}
		if !strings.Contains(chunkText, "DO NOT ANSWER YET") {
			t.Errorf("chunk %d missing 'DO NOT ANSWER YET'", i)
		}
		if strings.Contains(chunkText, "LATEST USER MESSAGE") {
			t.Errorf("intermediate chunk %d should not contain latest user message", i)
		}
	}

	// Verify ALL historical messages are present across historical chunks (not dropped!).
	historicalText := ""
	for i := 0; i < len(chunks)-1; i++ {
		for _, b := range chunks[i] {
			if t, ok := b["text"].(string); ok {
				historicalText += t
			}
		}
	}
	// Check all 10 user messages and 10 assistant replies are in historical chunks.
	for i := 0; i < 10; i++ {
		userMsg := strings.Repeat("x", 50)
		assistantMsg := strings.Repeat("y", 50)
		if !strings.Contains(historicalText, userMsg) {
			t.Errorf("historical chunks missing user message %d", i)
		}
		if !strings.Contains(historicalText, assistantMsg) {
			t.Errorf("historical chunks missing assistant message %d", i)
		}
	}

	// Verify final chunk has tool reminder (none in this case since no tools).
	if strings.Contains(finalChunkText, "client-side tools listed earlier") {
		t.Errorf("final chunk should not have tool reminder when no tools")
	}
}

func TestACPChunks_LargeHistoryWithTools(t *testing.T) {
	// Large history with tools should have tool reminder in final chunk.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	var messages []chatMessage
	for i := 0; i < 5; i++ {
		messages = append(messages, chatMessage{
			Role:    "user",
			Content: json.RawMessage(`"` + strings.Repeat("x", 50) + `"`),
		})
		messages = append(messages, chatMessage{
			Role:    "assistant",
			Content: json.RawMessage(`"` + strings.Repeat("y", 50) + `"`),
		})
	}
	messages = append(messages, chatMessage{
		Role:    "user",
		Content: json.RawMessage(`"LATEST USER MESSAGE"`),
	})

	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"test_tool","description":"Test tool","parameters":{"type":"object","properties":{}}}}`),
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    tools,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}

	// Verify final chunk has tool reminder.
	finalChunkText := ""
	for _, b := range chunks[len(chunks)-1] {
		if t, ok := b["text"].(string); ok {
			finalChunkText += t
		}
	}
	if !strings.Contains(finalChunkText, "client-side tools listed earlier") {
		t.Errorf("final chunk missing tool reminder: %s", finalChunkText)
	}
	if !strings.Contains(finalChunkText, "tool_calls JSON block") {
		t.Errorf("final chunk missing tool_calls instruction")
	}

	// Verify first chunk has tool instruction.
	firstChunkText := ""
	for _, b := range chunks[0] {
		if t, ok := b["text"].(string); ok {
			firstChunkText += t
		}
	}
	if !strings.Contains(firstChunkText, "SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING") {
		t.Errorf("first chunk missing tool instruction")
	}
	if !strings.Contains(firstChunkText, "test_tool") {
		t.Errorf("first chunk missing tool name")
	}
}

func TestACPChunks_OversizedSingleMessageTruncated(t *testing.T) {
	// A single huge historical message should be truncated, not dropped.
	// Use smaller maxBytes to force chunking and truncation.
	acpMaxChunkBytesOverride = 800
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// effectiveMaxBytes = 800 - 85 = 715. Need formatted message > 715.
	// Formatted: "--- message 1 role=user ---\n" + content + "\n" ≈ 35 + content.
	// So content needs to be > 680 bytes. Use 2000 to be safe.
	hugeContent := strings.Repeat("x", 2000)
	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"` + hugeContent + `"`)},
		{Role: "assistant", Content: json.RawMessage(`"ok"` )},
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}

	// Verify the huge message was truncated in historical chunks.
	foundTruncated := false
	for i := 0; i < len(chunks)-1; i++ {
		chunkText := ""
		for _, b := range chunks[i] {
			if t, ok := b["text"].(string); ok {
				chunkText += t
			}
		}
		if strings.Contains(chunkText, "[truncated historical message]") {
			foundTruncated = true
		}
		// Verify chunk size is within limit.
		if len(chunkText) > acpMaxChunkBytesOverride+200 {
			t.Errorf("chunk %d exceeds maxBytes: %d", i, len(chunkText))
		}
	}
	if !foundTruncated {
		t.Errorf("huge historical message should have been truncated")
	}

	// Verify latest user message is in final chunk.
	finalChunkText := ""
	for _, b := range chunks[len(chunks)-1] {
		if t, ok := b["text"].(string); ok {
			finalChunkText += t
		}
	}
	if !strings.Contains(finalChunkText, "LATEST USER MESSAGE") {
		t.Errorf("final chunk missing latest user message")
	}
	// The huge message should NOT be in final chunk (it's historical).
	if strings.Contains(finalChunkText, hugeContent[:50]) {
		t.Errorf("final chunk should not contain historical huge message")
	}
}

func TestACPChunks_TailStartAfterLastAssistant(t *testing.T) {
	// Verify tail starts after the last assistant message.
	// Use acpMaxChunkBytesOverride = 700 to force chunking (header ~480 + 4 messages > 700).
	acpMaxChunkBytesOverride = 700
	defer func() { acpMaxChunkBytesOverride = 0 }()

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"` + strings.Repeat("x", 100) + `"` )},
		{Role: "assistant", Content: json.RawMessage(`"` + strings.Repeat("y", 100) + `"` )},
		{Role: "user", Content: json.RawMessage(`"` + strings.Repeat("z", 100) + `"` )},
		{Role: "assistant", Content: json.RawMessage(`"` + strings.Repeat("w", 100) + `"` )},
		{Role: "user", Content: json.RawMessage(`"msg3 - TAIL START"` )},
		{Role: "user", Content: json.RawMessage(`"msg4 - ALSO TAIL"` )},
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}

	// Final chunk should contain msg3, msg4, and latest.
	finalChunkText := ""
	for _, b := range chunks[len(chunks)-1] {
		if t, ok := b["text"].(string); ok {
			finalChunkText += t
		}
	}
	if !strings.Contains(finalChunkText, "msg3 - TAIL START") {
		t.Errorf("final chunk missing msg3 (tail start)")
	}
	if !strings.Contains(finalChunkText, "msg4 - ALSO TAIL") {
		t.Errorf("final chunk missing msg4 (tail)")
	}
	if !strings.Contains(finalChunkText, "LATEST USER MESSAGE") {
		t.Errorf("final chunk missing latest user message")
	}

	// Historical chunks should contain msg1, reply1, msg2, reply2.
	historicalText := ""
	for i := 0; i < len(chunks)-1; i++ {
		for _, b := range chunks[i] {
			if t, ok := b["text"].(string); ok {
				historicalText += t
			}
		}
	}
	if !strings.Contains(historicalText, strings.Repeat("x", 100)) {
		t.Errorf("historical chunks missing msg1")
	}
	if !strings.Contains(historicalText, strings.Repeat("y", 100)) {
		t.Errorf("historical chunks missing reply1")
	}
	if !strings.Contains(historicalText, strings.Repeat("z", 100)) {
		t.Errorf("historical chunks missing msg2")
	}
	if !strings.Contains(historicalText, strings.Repeat("w", 100)) {
		t.Errorf("historical chunks missing reply2")
	}
	// But NOT msg3 onwards.
	if strings.Contains(historicalText, "msg3 - TAIL START") {
		t.Errorf("historical chunks should not contain tail messages")
	}
}

func TestACPChunks_NoAssistantMessages(t *testing.T) {
	// When no assistant messages, tail should be all messages (or at least last user).
	// Use larger messages to force chunking (header ~480, need total > 500).
	acpMaxChunkBytesOverride = 500
	defer func() { acpMaxChunkBytesOverride = 0 }()

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"` + strings.Repeat("x", 80) + `"` )},
		{Role: "user", Content: json.RawMessage(`"` + strings.Repeat("y", 80) + `"` )},
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}

	// With small maxBytes, should split into multiple chunks.
	if len(chunks) <= 1 {
		t.Errorf("expected multiple chunks for long user-only conversation, got %d", len(chunks))
	}

	// Final chunk should have latest user message.
	finalChunkText := ""
	for _, b := range chunks[len(chunks)-1] {
		if t, ok := b["text"].(string); ok {
			finalChunkText += t
		}
	}
	if !strings.Contains(finalChunkText, "LATEST USER MESSAGE") {
		t.Errorf("final chunk missing latest user message")
	}

	// Earlier messages should be in historical chunks.
	historicalText := ""
	for i := 0; i < len(chunks)-1; i++ {
		for _, b := range chunks[i] {
			if t, ok := b["text"].(string); ok {
				historicalText += t
			}
		}
	}
	if !strings.Contains(historicalText, strings.Repeat("x", 80)) {
		t.Errorf("historical chunks missing msg1")
	}
	if !strings.Contains(historicalText, strings.Repeat("y", 80)) {
		t.Errorf("historical chunks missing msg2")
	}
}

func TestACPChunks_MediaRefsTracked(t *testing.T) {
	// Verify media refs are tracked across all chunks.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// Audio attachment in a message (stages a file, populates mediaRefs).
	// Use input_audio block which stages a file to disk.
	audioBlock := []map[string]any{
		{
			"type": "input_audio",
			"input_audio": map[string]any{
				"data":   "AQIDBA==", // base64 dummy audio
				"format": "mp3",
			},
		},
	}
	audioJSON, _ := json.Marshal(audioBlock)

	var messages []chatMessage
	for i := 0; i < 5; i++ {
		messages = append(messages, chatMessage{
			Role:    "user",
			Content: json.RawMessage(`"` + strings.Repeat("x", 50) + `"`),
		})
		messages = append(messages, chatMessage{
			Role:    "assistant",
			Content: json.RawMessage(`"` + strings.Repeat("y", 50) + `"`),
		})
	}
	// Message with audio in tail.
	messages = append(messages, chatMessage{
		Role:    "user",
		Content: audioJSON,
	})

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}

	// Check that mediaRefs were populated.
	if len(plan.mediaRefs) == 0 {
		t.Errorf("mediaRefs should be populated with attachment paths")
	}

	// Verify audio block appears in final chunk (since it's in tail).
	foundAudio := false
	for _, b := range chunks[len(chunks)-1] {
		if b["type"] == "resource_link" {
			foundAudio = true
			break
		}
	}
	if !foundAudio {
		t.Errorf("audio attachment should be in final chunk as resource_link")
	}

	// Test releaseMedia cleans up activeMediaRef counts.
	plan.releaseMedia()
	if len(plan.mediaRefs) != 0 {
		t.Errorf("mediaRefs should be cleared after releaseMedia")
	}
}

func TestACPChunks_MaxPromptBytesErrorOnFinalChunk(t *testing.T) {
	// Test cfg.MaxPromptBytes + promptActionError on multi-chunk history.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// Only 1 assistant message early, so tailStart = 2 (many messages in tail).
	// Make tail messages large so final chunk exceeds MaxPromptBytes=500.
	var messages []chatMessage
	messages = append(messages, chatMessage{
		Role:    "user",
		Content: json.RawMessage(`"` + strings.Repeat("x", 100) + `"`),
	})
	messages = append(messages, chatMessage{
		Role:    "assistant",
		Content: json.RawMessage(`"` + strings.Repeat("y", 100) + `"`),
	})
	// These 5 user messages will be in the tail (tailStart = 2).
	for i := 0; i < 5; i++ {
		messages = append(messages, chatMessage{
			Role:    "user",
			Content: json.RawMessage(`"` + strings.Repeat("z", 100) + `"`),
		})
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	// Set MaxPromptBytes smaller than final chunk will be (tail has 5 * ~100 byte messages).
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp", MaxPromptBytes: 500, MaxPromptAction: promptActionError},
	}

	_, err := plan.ensureChunks()
	if err == nil {
		t.Fatalf("expected error for oversized final chunk, got nil")
	}
	// Verify it's the right error type (promptTooLargeErrorWithContext).
	if !strings.Contains(err.Error(), "exceeding max_prompt_bytes") {
		t.Errorf("expected max_prompt_bytes error, got: %v", err)
	}

	// Verify mediaRefs are cleaned up on error (no leak).
	if len(plan.mediaRefs) != 0 {
		t.Errorf("mediaRefs should be cleared on MaxPromptBytes error, got %d refs", len(plan.mediaRefs))
	}
}

func TestACPChunks_MaxPromptBytesPassOnFinalChunk(t *testing.T) {
	// Test cfg.MaxPromptBytes + promptActionError passes when final chunk fits.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"msg1"` )},
		{Role: "assistant", Content: json.RawMessage(`"reply1"` )},
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	// Set MaxPromptBytes larger than final chunk.
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp", MaxPromptBytes: 5000, MaxPromptAction: promptActionError},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed unexpectedly: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatalf("expected chunks, got none")
	}
}

func TestACPChunks_BuildChunksErrorReleasesMediaRefs(t *testing.T) {
	// Test that mid-buildChunks error releases acquired media refs.
	// This is hard to trigger without mocking messageContent to fail.
	// We'll test by providing invalid content that messageContent rejects.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// Invalid content: not string or array.
	invalidContent := json.RawMessage(`123`)

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"valid msg"` )},
		{Role: "user", Content: invalidContent}, // This will cause messageContent to error
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	_, err := plan.ensureChunks()
	if err == nil {
		t.Fatalf("expected error for invalid content, got nil")
	}

	// Verify mediaRefs are cleaned up on error (no leak).
	if len(plan.mediaRefs) != 0 {
		t.Errorf("mediaRefs should be cleared on buildChunks error, got %d refs", len(plan.mediaRefs))
	}
}

func TestACPChunks_LastAssistantIsLastMessage(t *testing.T) {
	// When lastAssistant == len(messages)-1, tailStart becomes len(messages)-1,
	// so only the last message is in tail. This is handled by the clamp in buildChunks.
	acpMaxChunkBytesOverride = 1200
	defer func() { acpMaxChunkBytesOverride = 0 }()

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"msg1"` )},
		{Role: "assistant", Content: json.RawMessage(`"reply1"` )},
		{Role: "user", Content: json.RawMessage(`"msg2"` )},
		{Role: "assistant", Content: json.RawMessage(`"reply2 - LAST"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    nil,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}

	// Should be single chunk (only 4 messages, fits in 1200).
	if len(chunks) != 1 {
		t.Errorf("expected single chunk, got %d", len(chunks))
	}

	// The single chunk should contain all messages.
	chunkText := ""
	for _, b := range chunks[0] {
		if t, ok := b["text"].(string); ok {
			chunkText += t
		}
	}
	if !strings.Contains(chunkText, "msg1") {
		t.Errorf("chunk missing msg1")
	}
	if !strings.Contains(chunkText, "reply2 - LAST") {
		t.Errorf("chunk missing last assistant message")
	}
}

func TestACPChunks_HeaderExceedsMaxBytes(t *testing.T) {
	// Test when header (with many tools) exceeds maxBytes.
	// This is an edge case; we just verify it doesn't panic.
	acpMaxChunkBytesOverride = 200 // Very small
	defer func() { acpMaxChunkBytesOverride = 0 }()

	// Many tools to make header large.
	var tools []json.RawMessage
	for i := 0; i < 20; i++ {
		tools = append(tools, json.RawMessage(`{"type":"function","function":{"name":"tool`+string(rune('a'+i))+`","description":"Tool","parameters":{"type":"object","properties":{}}}}`))
	}

	messages := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"Hello"` )},
		{Role: "assistant", Content: json.RawMessage(`"Hi"` )},
		{Role: "user", Content: json.RawMessage(`"LATEST USER MESSAGE"` )},
	}

	req := chatCompletionRequest{
		Messages: messages,
		Tools:    tools,
	}
	plan := &acpPlan{
		chatReq: req,
		opts:    agyOptions{},
		cfg:     pluginConfig{Workdir: "/tmp"},
	}

	chunks, err := plan.ensureChunks()
	if err != nil {
		t.Fatalf("ensureChunks failed: %v", err)
	}
	// Should produce at least 1 chunk without panic.
	if len(chunks) == 0 {
		t.Errorf("expected at least 1 chunk")
	}
}