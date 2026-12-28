package classifier

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestScoreReplyVerdict(t *testing.T) {
	for _, tc := range []struct {
		label             string
		high, medium, low int
	}{
		{LabelPraiseStrong, 12, 12, 0},
		{LabelPraise, 6, 6, 0},
		{LabelEngaged, 0, 0, 0},
		{LabelNeutral, 0, 0, 0},
		{LabelReject, -12, 0, 0},
		{"unknown", 0, 0, 0},
		{"", 0, 0, 0},
		{"  PrAiSe_StRoNg\n", 12, 12, 0},
		{" REJECT ", -12, 0, 0},
	} {
		for confidence, want := range map[string]int{
			ConfidenceHigh: tc.high, ConfidenceMedium: tc.medium, ConfidenceLow: tc.low,
			"unknown": 0, "": 0,
		} {
			for _, input := range []string{confidence, "\t" + strings.ToUpper(confidence) + " \n"} {
				if got := ScoreReplyVerdict(tc.label, input); got != want {
					t.Errorf("ScoreReplyVerdict(%q, %q) = %d, want %d", tc.label, input, got, want)
				}
			}
		}
	}
}

func TestScoreRepliesChatBatchAndChunking(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		serveReplyBatch(t, w, r)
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
	want := map[int]ReplyVerdict{
		1: {Label: LabelPraiseStrong, Confidence: ConfidenceHigh, Reason: "laughing at meme", Score: 12},
		2: {Label: LabelEngaged, Confidence: ConfidenceMedium, Reason: "just mild teasing"},
		3: {Label: LabelPraise, Confidence: ConfidenceLow, Reason: "unclear post approval"},
		4: {Label: LabelReject, Confidence: ConfidenceHigh, Reason: "rejects the post", Score: -12},
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func serveReplyBatch(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.URL.Path != "/chat/completions" {
		t.Errorf("unexpected path %s", r.URL.Path)
	}
	if got := r.Header.Get("x-opencode-session"); got != "ses_test" {
		t.Errorf("session header = %q", got)
	}
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
		return
	}
	if req.MaxTokens != 200 {
		t.Errorf("max_tokens = %d, want 200", req.MaxTokens)
	}
	var payload string
	user, _ := req.Messages[1].Content.(string)
	if strings.Contains(user, "ID=1") {
		payload = "```json\n" + `{"items":[
				{"id":2,"reason":"just mild teasing","label":"engaged","confidence":"medium"},
				{"id":1,"reason":" laughing at meme ","label":" PRAISE_STRONG ","confidence":" High "}
			]}` + "\n```"
	} else {
		payload = `{"items":[
				{"id":3,"reason":"unclear post approval","label":"praise","confidence":"maybe"},
				{"id":4,"reason":"rejects the post","label":"reject","confidence":"high"}
			]}`
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": payload}}},
	})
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
		{"omitted", 200, `{"items":[{"id":2,"label":"neutral"}]}`, true},
		{"unknown label", 200, `{"items":[{"id":1,"label":"negative","confidence":"high"}]}`, true},
		{"missing label", 200, `{"items":[{"id":1,"confidence":"high"}]}`, true},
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

func TestRateLimitError(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		want         time.Duration
	}{
		{"seconds", "37", 37 * time.Second},
		{"absent", "", 0},
		{"invalid", "later", 0},
		{"negative", "-3", 0},
		{"expired", "Sun, 06 Nov 1994 08:49:37 GMT", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				http.Error(w, "slow down", http.StatusTooManyRequests)
			}))
			defer srv.Close()
			client, err := New(Config{APIKey: "test", BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ScoreReplies(t.Context(), []ReplyInput{{ID: 1}})
			var limit *RateLimitError
			if !errors.As(err, &limit) || errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("expected rate limit error, got %v", err)
			}
			if limit.StatusCode != 429 || limit.Message != "slow down" || limit.RetryAfter != tc.want {
				t.Errorf("got %+v, want retry after %s", *limit, tc.want)
			}
		})
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	before := time.Until(deadline)
	got := parseRetryAfter(deadline.Format(http.TimeFormat))
	if got > before || got < time.Until(deadline) {
		t.Errorf("retry after = %s, want until %s", got, deadline)
	}
}

func TestScoreRepliesSystemOneDualGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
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
		{ID: 4, ReplyBody: "ору"},
		{ID: 5, ReplyBody: "класс"},
		{ID: 6, ReplyBody: "сомнительно"},
		{ID: 7, ReplyBody: "не, ну такое"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]ReplyVerdict{
		1: {Label: LabelReject, Confidence: ConfidenceHigh, Score: -12},
		2: {Label: LabelNeutral, Confidence: ConfidenceLow},
		3: {Label: LabelNeutral, Confidence: ConfidenceLow},
		4: {Label: LabelPraiseStrong, Confidence: ConfidenceHigh, Score: 12},
		5: {Label: LabelPraise, Confidence: ConfidenceMedium, Score: 6},
		6: {Label: LabelNeutral, Confidence: ConfidenceMedium},
		7: {Label: LabelNeutral, Confidence: ConfidenceHigh},
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func dualGateResponse(state string) systemOneResponse {
	rating := 0.96
	var intensity systemOneAnswer
	switch {
	case strings.Contains(state, "кринж"):
		intensity = systemOneAnswer{Score: 0, Confidence: 0.99}
	case strings.Contains(state, "неуверен"):
		intensity = systemOneAnswer{Score: 3.5, Confidence: 0.20}
	case strings.Contains(state, "ору"):
		intensity = systemOneAnswer{Score: 4, Confidence: 0.95}
	case strings.Contains(state, "класс"):
		intensity = systemOneAnswer{Score: 3, Confidence: 0.60}
	case strings.Contains(state, "сомнительно"):
		intensity = systemOneAnswer{Score: 0, Confidence: 0.60}
	case strings.Contains(state, "не, ну такое"):
		intensity = systemOneAnswer{Score: 1, Confidence: 0.95}
	default:
		rating = 0.20
		intensity = systemOneAnswer{Score: 0, Confidence: 0.95}
	}
	return systemOneResponse{Answers: map[string]systemOneAnswer{
		"is_rating": {Noul: rating}, "intensity": intensity,
	}}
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
