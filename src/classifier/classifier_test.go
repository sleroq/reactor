package classifier

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScoreRepliesChatBatchAndChunking(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("x-opencode-session"); got != "ses_test" {
			t.Errorf("session header = %q", got)
		}
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		var payload string
		user, _ := req.Messages[1].Content.(string)
		if strings.Contains(user, "ID=1") {
			payload = "```json\n" + `{"items":[{"id":1,"is_rating":true,"score":8.6},` +
				`{"id":2,"is_rating":true,"score":2.0}]}` + "\n```"
		} else {
			payload = `{"items":[{"id":3,"is_rating":false,"score":-8},{"id":4,"is_rating":true,"score":-12}]}`
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": payload}}},
		})
	}))
	defer srv.Close()

	client, err := New(Config{
		APIKey:     "test-key",
		BaseURL:    srv.URL,
		Model:      "hy4-flash",
		SessionID:  "ses_test",
		BatchSize:  2,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := client.ScoreReplies(t.Context(), []ReplyInput{
		{ID: 1, ParentPhoto: true, ReplyBody: "Ахахах"},
		{ID: 2, ReplyBody: "слабо"},
		{ID: 3, ReplyBody: "дискуссия"},
		{ID: 4, ReplyBody: "кринж"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	want := map[int]int{1: 9, 2: 0, 3: 0, 4: -9}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("id %d: got %d, want %d", id, got[id], w)
		}
	}
}

func TestScoreRepliesChatErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		content string
		invalid bool
	}{
		{"refusal", 200, "Sorry, I cannot answer this question.", true},
		{"malformed", 200, "{bad}", true},
		{"omitted", 200, "{}", true},
		{"rate limit", 429, "", false},
		{"unavailable", 503, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]string{"content": tc.content}}},
				})
			}))
			defer srv.Close()
			client, err := New(Config{APIKey: "test", BaseURL: srv.URL, Model: "hy4-flash", HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ScoreReplies(t.Context(), []ReplyInput{{ID: 1}})
			if err == nil || errors.Is(err, ErrInvalidResponse) != tc.invalid {
				t.Fatalf("error = %v; want invalid response = %t", err, tc.invalid)
			}
		})
	}
}

func TestScoreRepliesSystemOneDualGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(dualGateResponse(req.State))
	}))
	defer srv.Close()

	client, err := New(Config{
		APIKey:     "test-key",
		BaseURL:    srv.URL,
		Model:      "jev-1.16",
		API:        APISystemOne,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.ScoreReplies(t.Context(), []ReplyInput{
		{ID: 1, ReplyBody: "кринж"},
		{ID: 2, ReplyBody: "неуверен"},
		{ID: 3, ReplyBody: "обычное обсуждение"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got[1] != -9 || got[2] != 0 || got[3] != 0 {
		t.Fatalf("got %+v, want {1:-9 2:0 3:0}", got)
	}
}

func dualGateResponse(state string) systemOneResponse {
	switch {
	case strings.Contains(state, "кринж"):
		return systemOneResponse{Answers: map[string]systemOneAnswer{
			"is_rating": {Noul: 0.96}, "intensity": {Score: 0.0, Confidence: 0.99},
		}}
	case strings.Contains(state, "неуверен"):
		return systemOneResponse{Answers: map[string]systemOneAnswer{
			"is_rating": {Noul: 0.90}, "intensity": {Score: 3.5, Confidence: 0.20},
		}}
	default:
		return systemOneResponse{Answers: map[string]systemOneAnswer{
			"is_rating": {Noul: 0.20}, "intensity": {Score: 0.5, Confidence: 0.95},
		}}
	}
}

func TestScoreEmojiModes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]string{"content": `{"score": -8}`}}},
			})
		case "/systemone":
			_ = json.NewEncoder(w).Encode(systemOneResponse{Answers: map[string]systemOneAnswer{
				"score": {Score: 3.6, Confidence: 0.95},
			}})
		default:
			http.Error(w, "bad path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	chatClient, err := New(Config{APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	if sc, err := chatClient.ScoreEmoji(t.Context(), "😠"); err != nil || sc != -8 {
		t.Fatalf("chat emoji = %d, %v; want -8", sc, err)
	}

	sysClient, err := New(Config{APIKey: "k", BaseURL: srv.URL, API: APISystemOne, Model: "jev-1.16"})
	if err != nil {
		t.Fatal(err)
	}

	checkCustomEmojiFallback(t, chatClient, sysClient)
	if sc, err := sysClient.ScoreEmoji(t.Context(), "💚"); err != nil || sc != 8 {
		t.Fatalf("systemone emoji = %d, %v; want 8", sc, err)
	}
}

func checkCustomEmojiFallback(t *testing.T, chatClient, sysClient *Client) {
	t.Helper()
	if _, _, err := chatClient.ScoreCustomEmoji(t.Context(), "👤", nil, ""); err == nil {
		t.Error("placeholder without image should fail")
	}
	if sc, _, err := chatClient.ScoreCustomEmoji(t.Context(), "😠", nil, ""); err != nil || sc != -8 {
		t.Errorf("chat alt fallback = %d, %v", sc, err)
	}
	if sc, _, err := sysClient.ScoreCustomEmoji(t.Context(), "💚", []byte{1}, "image/png"); err != nil || sc != 8 {
		t.Errorf("systemone alt fallback = %d, %v", sc, err)
	}
	if _, _, err := sysClient.ScoreCustomEmoji(t.Context(), "👤", []byte{1}, "image/png"); err == nil {
		t.Error("systemone placeholder should fail")
	}
}

func readChatContent(t *testing.T, r *http.Request, instruction string) json.RawMessage {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
		t.Errorf("invalid chat request: %+v, %v", req, err)
		return nil
	}
	if req.Messages[0].Role != "system" || !strings.Contains(string(req.Messages[0].Content), instruction) || req.Messages[1].Role != "user" {
		t.Errorf("unexpected messages: %+v", req.Messages)
	}

	return req.Messages[1].Content
}

func TestScoreCustomEmojiVision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := readChatContent(t, r, "visual sticker")
		want := `[{"type":"text","text":"Base emoji (alt hint only): 👤"},` +
			`{"type":"image_url","image_url":{"url":"data:image/webp;base64,AQID"}}]`
		if string(content) != want {
			t.Errorf("unexpected multimodal request: %s", content)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":-7,\"reason\":\"Mocking clown face\"}"}}]}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	score, reason, err := c.ScoreCustomEmoji(t.Context(), "👤", []byte{1, 2, 3}, "image/webp")
	if err != nil || score != -7 || reason != "Mocking clown face" {
		t.Fatalf("got %d %q %v", score, reason, err)
	}
}

func TestScoreContextualReaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := readChatContent(t, r, "NOT positive!")
		var state string
		if err := json.Unmarshal(content, &state); err != nil {
			t.Errorf("invalid state: %v", err)
			return
		}
		switch state {
		case "Parent: [PHOTO] Абсурдный мем\nReaction: 😭":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":6,\"reason\":\"Crying with laughter\"}"}}]}`))
		case "Parent: [FWD] Потерял работу\nReaction: 😭":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":-4,\"reason\":\"Sympathy for job loss\"}"}}]}`))
		default:
			t.Errorf("unexpected context %v", state)
		}
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in     ReactionContextInput
		score  int
		reason string
	}{
		{ReactionContextInput{Emoticon: "😭", ParentPhoto: true, ParentBody: "Абсурдный мем"}, 6, "Crying with laughter"},
		{ReactionContextInput{Emoticon: "😭", ParentFwd: true, ParentBody: "Потерял работу"}, -4, "Sympathy for job loss"},
	} {
		score, reason, err := c.ScoreContextualReaction(t.Context(), tc.in)
		if err != nil || score != tc.score || reason != tc.reason {
			t.Errorf("%+v: got %d %q %v", tc, score, reason, err)
		}
	}
}
