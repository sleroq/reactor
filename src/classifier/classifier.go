package classifier

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-faster/errors"
)

var ErrInvalidResponse = errors.New("invalid classifier response")

const (
	APIChat      = "chat"
	APISystemOne = "systemone"

	DefaultChatBaseURL      = "https://opencode.ai/inference/go/openai/v1"
	DefaultSystemOneBaseURL = "https://opencode.ai/inference/go/systemone/v1"
	DefaultModel            = "hy4-flash"
	DefaultSessionID        = "ses_reactor"
	DefaultBatchSize        = 20

	CurrentReplyPromptVersion = 2

	LabelPraiseStrong = "praise_strong"
	LabelPraise       = "praise"
	LabelEngaged      = "engaged"
	LabelNeutral      = "neutral"
	LabelReject       = "reject"

	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"

	systemOneMinRatingP = 0.75
	systemOneMinConf    = 0.40
	systemOneHighConf   = 0.75
	maxParentRunes      = 350
	maxReplyRunes       = 350
)

type Config struct {
	APIKey          string
	BaseURL         string
	Model           string
	API             string // "chat" (default) or "systemone"
	SessionID       string
	ReasoningEffort string // optional; defaults to "none" for hy4-flash
	BatchSize       int
	HTTPClient      *http.Client
}

type ReplyInput struct {
	ID          int
	ParentBody  string
	ParentPhoto bool
	ParentFwd   bool
	ReplyBody   string
}

type ReplyVerdict struct {
	Label      string
	Confidence string
	Reason     string
	Score      int
}

func ScoreReplyVerdict(label, confidence string) int {
	confidence = strings.ToLower(strings.TrimSpace(confidence))
	if confidence != ConfidenceHigh && confidence != ConfidenceMedium {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(label)) {
	case LabelPraiseStrong:
		return 12
	case LabelPraise:
		return 6
	case LabelReject:
		if confidence == ConfidenceHigh {
			return -12
		}
	}
	return 0
}

type ReactionContextInput struct {
	ParentBody  string
	ParentPhoto bool
	ParentFwd   bool
	Emoticon    string
}

type Client struct {
	cfg  Config
	http *http.Client
}

func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("classifier api key is required")
	}
	cfg.API = cmp.Or(cfg.API, APIChat)
	cfg.Model = cmp.Or(cfg.Model, DefaultModel)
	switch cfg.API {
	case APIChat:
		cfg.BaseURL = cmp.Or(cfg.BaseURL, DefaultChatBaseURL)
		if cfg.Model == "hy4-flash" {
			cfg.ReasoningEffort = cmp.Or(cfg.ReasoningEffort, "none")
		}
	case APISystemOne:
		cfg.BaseURL = cmp.Or(cfg.BaseURL, DefaultSystemOneBaseURL)
	default:
		return nil, errors.Errorf("unsupported classifier api %q", cfg.API)
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	cfg.SessionID = cmp.Or(cfg.SessionID, DefaultSessionID)
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	return &Client{cfg: cfg, http: httpClient}, nil
}

func (c *Client) Model() string {
	return c.cfg.Model
}

// ScoreReplies classifies each reply's stance toward its parent post.
func (c *Client) ScoreReplies(ctx context.Context, inputs []ReplyInput) (map[int]ReplyVerdict, error) {
	if c.cfg.API == APISystemOne {
		return c.scoreRepliesSystemOne(ctx, inputs)
	}
	out := make(map[int]ReplyVerdict, len(inputs))
	for start := 0; start < len(inputs); start += c.cfg.BatchSize {
		end := min(start+c.cfg.BatchSize, len(inputs))
		part, err := c.scoreRepliesChatBatch(ctx, inputs[start:end])
		if err != nil {
			return nil, err
		}
		maps.Copy(out, part)
	}
	return out, nil
}

// ScoreEmoji rates an unknown emoji reaction on [-10, 10].
func (c *Client) ScoreEmoji(ctx context.Context, emoticon string) (int, error) {
	if strings.TrimSpace(emoticon) == "" {
		return 0, errors.New("empty emoticon")
	}
	state := "Telegram emoji reaction: " + emoticon
	if c.cfg.API == APISystemOne {
		return c.scoreEmojiSystemOne(ctx, state, emojiInstruction, emojiScoreCriteria)
	}
	score, _, err := c.scoreEmojiChat(ctx, emojiSystemPrompt, state)
	return score, err
}

func (c *Client) ScoreCustomEmoji(ctx context.Context, alt string, image []byte, mimeType string) (int, string, error) {
	alt = strings.TrimSpace(alt)
	if len(image) == 0 || c.cfg.API == APISystemOne {
		if alt == "" || strings.TrimRight(alt, "\ufe0f\ufe0e") == "👤" {
			return 0, "", errors.New("custom emoji has no usable preview or alt")
		}
		score, err := c.ScoreEmoji(ctx, alt)
		return score, "", err
	}
	dataURL := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(image)
	return c.scoreEmojiChat(ctx, customEmojiSystemPrompt, []chatPart{
		{Type: "text", Text: "Base emoji (alt hint only): " + alt},
		{Type: "image_url", ImageURL: &chatImageURL{URL: dataURL}},
	})
}

func (c *Client) ScoreContextualReaction(ctx context.Context, in ReactionContextInput) (int, string, error) {
	if strings.TrimSpace(in.Emoticon) == "" {
		return 0, "", errors.New("empty emoticon")
	}
	state := formatParent(in.ParentBody, in.ParentPhoto, in.ParentFwd) + "\nReaction: " + in.Emoticon
	if c.cfg.API == APISystemOne {
		score, err := c.scoreEmojiSystemOne(ctx, state, reactionContextRubric, contextScoreCriteria)
		return score, "", err
	}
	return c.scoreEmojiChat(ctx, reactionContextRubric+reactionJSON, state)
}

func formatParent(body string, photo, fwd bool) string {
	var tags []string
	if fwd {
		tags = append(tags, "[FWD]")
	}
	if photo {
		tags = append(tags, "[PHOTO]")
	}
	parent := truncateRunes(strings.TrimSpace(body), maxParentRunes)
	if parent == "" {
		parent = "[media without text]"
	}
	prefix := ""
	if len(tags) > 0 {
		prefix = strings.Join(tags, " ") + " "
	}
	return "Parent: " + prefix + parent
}

func formatReplyState(in ReplyInput) string {
	parent := formatParent(in.ParentBody, in.ParentPhoto, in.ParentFwd)
	reply := truncateRunes(strings.TrimSpace(in.ReplyBody), maxReplyRunes)
	return parent + "\nReply: " + reply
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

type chatRequest struct {
	Model           string        `json:"model"`
	Temperature     float64       `json:"temperature"`
	MaxTokens       int           `json:"max_tokens"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	ResponseFormat  *chatRespFmt  `json:"response_format,omitempty"`
	Messages        []chatMessage `json:"messages"`
}

type chatRespFmt struct {
	Type string `json:"type"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []chatPart
}

type chatPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type chatBatchPayload struct {
	Items []struct {
		ID         int    `json:"id"`
		Reason     string `json:"reason"`
		Label      string `json:"label"`
		Confidence string `json:"confidence"`
	} `json:"items"`
}

type chatEmojiPayload struct {
	Score  *float64 `json:"score"`
	Reason string   `json:"reason"`
}

func (c *Client) scoreRepliesChatBatch(ctx context.Context, batch []ReplyInput) (map[int]ReplyVerdict, error) {
	var b strings.Builder
	for i, in := range batch {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		fmt.Fprintf(&b, "ID=%d\n%s", in.ID, formatReplyState(in))
	}
	maxTokens := max(200, len(batch)*95)
	if c.cfg.ReasoningEffort == "" {
		maxTokens = max(750, len(batch)*280)
	}
	content, err := c.callChat(ctx, replyBatchSystemPrompt, b.String(), maxTokens)
	if err != nil {
		return nil, err
	}
	return parseReplyBatch(content, batch)
}

func parseReplyBatch(content string, batch []ReplyInput) (map[int]ReplyVerdict, error) {
	rawJSON, err := extractJSONObject(content)
	if err != nil {
		return nil, errors.Errorf("%w: extracting reply batch json: %v", ErrInvalidResponse, err)
	}
	var parsed chatBatchPayload
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil, errors.Errorf("%w: decoding reply batch json: %v", ErrInvalidResponse, err)
	}
	byID := make(map[int]ReplyVerdict, len(parsed.Items))
	for _, item := range parsed.Items {
		label := strings.ToLower(strings.TrimSpace(item.Label))
		switch label {
		case LabelPraiseStrong, LabelPraise, LabelEngaged, LabelNeutral, LabelReject:
		default:
			return nil, errors.Errorf("%w: unknown label %q for reply id %d", ErrInvalidResponse, item.Label, item.ID)
		}
		confidence := strings.ToLower(strings.TrimSpace(item.Confidence))
		if confidence != ConfidenceHigh && confidence != ConfidenceMedium {
			confidence = ConfidenceLow
		}
		byID[item.ID] = ReplyVerdict{
			Label: label, Confidence: confidence, Reason: strings.TrimSpace(item.Reason),
			Score: ScoreReplyVerdict(label, confidence),
		}
	}
	out := make(map[int]ReplyVerdict, len(batch))
	for _, in := range batch {
		verdict, ok := byID[in.ID]
		if !ok {
			return nil, errors.Errorf("%w: classifier omitted reply id %d", ErrInvalidResponse, in.ID)
		}
		out[in.ID] = verdict
	}
	return out, nil
}

func (c *Client) scoreEmojiChat(ctx context.Context, prompt string, userContent any) (int, string, error) {
	maxTokens := 60
	if c.cfg.ReasoningEffort == "" {
		maxTokens = 400
	}
	content, err := c.callChat(ctx, prompt, userContent, maxTokens)
	if err != nil {
		return 0, "", err
	}
	rawJSON, err := extractJSONObject(content)
	if err != nil {
		return 0, "", errors.Errorf("extracting emoji json: %w", err)
	}
	var parsed chatEmojiPayload
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return 0, "", errors.Errorf("decoding emoji json: %w", err)
	}
	if parsed.Score == nil {
		return 0, "", errors.New("missing emoji score")
	}
	return clampInt(int(math.Round(*parsed.Score)), -10, 10), strings.TrimSpace(parsed.Reason), nil
}

func (c *Client) callChat(ctx context.Context, systemPrompt string, userPrompt any, maxTokens int) (string, error) {
	reqBody := chatRequest{
		Model:           c.cfg.Model,
		Temperature:     0,
		MaxTokens:       maxTokens,
		ReasoningEffort: c.cfg.ReasoningEffort,
		ResponseFormat:  &chatRespFmt{Type: "json_object"},
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}
	var resp chatResponse
	if err := c.postJSON(ctx, c.cfg.BaseURL+"/chat/completions", reqBody, &resp); err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", errors.New("empty chat completion choices")
	}
	return resp.Choices[0].Message.Content, nil
}

type systemOneRequest struct {
	Model     string                       `json:"model"`
	State     string                       `json:"state"`
	Questions map[string]systemOneQuestion `json:"questions"`
}

type systemOneQuestion struct {
	Type         string   `json:"type"`
	Instructions string   `json:"instructions"`
	Criteria     []string `json:"criteria,omitempty"`
}

type systemOneResponse struct {
	Answers map[string]systemOneAnswer `json:"answers"`
}

type systemOneAnswer struct {
	Type       string  `json:"type"`
	Noul       float64 `json:"noul"`
	Score      float64 `json:"score"`
	Confidence float64 `json:"confidence"`
}

func (c *Client) scoreRepliesSystemOne(ctx context.Context, inputs []ReplyInput) (map[int]ReplyVerdict, error) {
	out := make(map[int]ReplyVerdict, len(inputs))
	for _, in := range inputs {
		reqBody := systemOneRequest{
			Model: c.cfg.Model,
			State: formatReplyState(in),
			Questions: map[string]systemOneQuestion{
				"is_rating": {
					Type:         "noul",
					Instructions: isRatingInstruction,
				},
				"intensity": {
					Type:         "score",
					Instructions: intensityInstruction,
					Criteria:     replyIntensityCriteria,
				},
			},
		}
		var resp systemOneResponse
		if err := c.postJSON(ctx, c.cfg.BaseURL+"/systemone", reqBody, &resp); err != nil {
			return nil, err
		}
		ratingAns, okR := resp.Answers["is_rating"]
		scoreAns, okS := resp.Answers["intensity"]
		if !okR || !okS {
			return nil, errors.New("incomplete systemone reply response")
		}
		out[in.ID] = systemOneReplyVerdict(ratingAns.Noul, scoreAns)
	}
	return out, nil
}

func systemOneReplyVerdict(ratingP float64, intensity systemOneAnswer) ReplyVerdict {
	if ratingP < systemOneMinRatingP || intensity.Confidence < systemOneMinConf {
		return ReplyVerdict{Label: LabelNeutral, Confidence: ConfidenceLow}
	}
	confidence := ConfidenceMedium
	if intensity.Confidence >= systemOneHighConf {
		confidence = ConfidenceHigh
	}
	score := math.Round((intensity.Score - 2) * 4.5)
	label := LabelNeutral
	switch {
	case score >= 7:
		label = LabelPraiseStrong
	case score >= 3:
		label = LabelPraise
	case score <= -7 && confidence == ConfidenceHigh:
		label = LabelReject
	}
	return ReplyVerdict{Label: label, Confidence: confidence, Score: ScoreReplyVerdict(label, confidence)}
}

func (c *Client) scoreEmojiSystemOne(ctx context.Context, state, instruction string, criteria []string) (int, error) {
	reqBody := systemOneRequest{
		Model: c.cfg.Model,
		State: state,
		Questions: map[string]systemOneQuestion{
			"score": {
				Type:         "score",
				Instructions: instruction,
				Criteria:     criteria,
			},
		},
	}
	var resp systemOneResponse
	if err := c.postJSON(ctx, c.cfg.BaseURL+"/systemone", reqBody, &resp); err != nil {
		return 0, err
	}
	ans, ok := resp.Answers["score"]
	if !ok {
		return 0, errors.New("missing score in systemone emoji response")
	}
	return clampInt(int(math.Round((ans.Score-2.0)*5.0)), -10, 10), nil
}

type RateLimitError struct {
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("classifier http %d: %s", e.StatusCode, e.Message)
}

func (c *Client) postJSON(ctx context.Context, url string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.Errorf("encoding classifier request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return errors.Errorf("building classifier request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "opencode/1.0")
	if c.cfg.SessionID != "" {
		req.Header.Set("x-opencode-session", c.cfg.SessionID)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return errors.Errorf("calling classifier api: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return errors.Errorf("reading classifier response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		msg = msg[:min(len(msg), 250)]
		if resp.StatusCode == http.StatusTooManyRequests {
			return &RateLimitError{
				StatusCode: resp.StatusCode,
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
				Message:    msg,
			}
		}
		return errors.Errorf("classifier http %d: %s", resp.StatusCode, msg)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return errors.Errorf("decoding classifier response: %w", err)
	}
	return nil
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && seconds <= math.MaxInt64/uint64(time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(date))
	}
	return 0
}

func clampInt(v, low, high int) int {
	return min(max(v, low), high)
}

func extractJSONObject(text string) (string, error) {
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return "", errors.Errorf("no json object in response: %q", truncateRunes(strings.TrimSpace(text), 120))
	}
	return text[start : end+1], nil
}
