package ai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultBaseURL is OpenRouter's OpenAI-compatible root. Any provider that
	// serves POST {base}/chat/completions with a bearer key works instead:
	// set AI_BASE_URL to something like https://inference.example.com/v1.
	defaultBaseURL = "https://openrouter.ai/api/v1"
	// defaultModel is only sensible for defaultBaseURL; a self-hosted provider
	// needs its own model id or alias (e.g. "default" on the inference gateway).
	defaultModel = "anthropic/claude-sonnet-4.5"

	// aiRequestTimeout is one Chat Completions call. A self-hosted engine can
	// spend a while on the answer: the color analysis prompt yields a few
	// hundred to a couple of thousand tokens including reasoning, and a shared
	// gateway may queue the request behind someone else's work first.
	aiRequestTimeout = 5 * time.Minute

	colorAnalysisPrompt = `You are a professional UI/UX designer and artist with a strong background in color theory and accessibility guidelines. You are working on the theme for a desktop window manager, and need to design a gradient for when the attached image is set as the desktop wallpaper. Please design a gradient that will work well as the color for the focused window's border!

- Think about the mood of the image and how you can use the UI colors to enhance it.
- Apply your extensive knowledge of color theory to design the perfect gradient for this wallpaper.
- The most important task is to balance adequate contrast for readability with pleasing colors that are harmonious with the image's color palette.
- The "gradient_from" color must have adequate contrast as background for black text.
- Make sure all parts of the gradient pop against the background, especially at the top and the bottom of the image! Use colors that are at least somewhat vibrant because of this, avoid grays if possible.
- You can choose to use two similar colors for a subtle gradient, or distinct ones if the composition calls for it.
- The gradient direction should compliment the image, but keep in mind that the bottom and top of the image are the most important areas for contrast!
- Keep in mind that the colors should have enough contrast to be readable, but must not clash with the image's colors.

(Reminder: A gradient direction of 135 degrees goes from the top left to the bottom right, 180 degrees goes from top to bottom, etc.)

Reply only with a JSON object with the following format. Do not include any additional text or comments.

{"gradient_from": "#34495e", "gradient_to": "#456789", "gradient_angle": 45}`

	translationPrompt = `Given the following metadata about a Bing wallpaper image, provide a clean title and a short subtitle describing the location or subject of the image. Write both in %s.

Image title: %s
Image copyright: %s

Reply only with a JSON object with the following format. Do not include any additional text or comments.

{"title": "Clean descriptive title", "description": "Short subtitle about the location or subject"}`
)

// TranslationResult contains the translated title and description
type TranslationResult struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// Config is the OpenAI-compatible provider the analyzer talks to.
//
// Everything is plain Chat Completions: a bearer key in Authorization, one
// user message, a JSON answer. OpenRouter and self-hosted gateways (the
// inference gateway in front of vLLM, LiteLLM, Ollama's OpenAI surface)
// all accept this, so switching providers is a config change, not a code one.
type Config struct {
	// BaseURL is the provider root, without /chat/completions.
	// Default: https://openrouter.ai/api/v1
	BaseURL string
	// APIKey is sent as the bearer token. Required.
	APIKey string
	// Model is the model id or alias to request.
	// Default: anthropic/claude-sonnet-4.5
	Model string
	// ReasoningEffort sets the `reasoning_effort` field ("low", "medium",
	// "high", ...). Empty leaves it unset, so the provider decides.
	ReasoningEffort string
}

// Analyzer handles AI-powered color analysis of images
type Analyzer struct {
	baseURL    string
	apiKey     string
	model      string
	reasoning  string
	httpClient *http.Client
}

// NewAnalyzer creates a new AI analyzer
func NewAnalyzer(cfg Config) *Analyzer {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	model := cfg.Model
	if model == "" {
		model = defaultModel
	}

	return &Analyzer{
		baseURL:   baseURL,
		apiKey:    cfg.APIKey,
		model:     model,
		reasoning: cfg.ReasoningEffort,
		httpClient: &http.Client{
			Timeout: aiRequestTimeout,
		},
	}
}

// providerName is the base URL's host, for error messages.
func (a *Analyzer) providerName() string {
	if i := strings.Index(a.baseURL, "://"); i >= 0 {
		return a.baseURL[i+3:]
	}
	return a.baseURL
}

func (a *Analyzer) isOpenRouter() bool {
	return strings.Contains(a.baseURL, "openrouter.ai")
}

// chatRequest is a Chat Completions request body. It is OpenAI-shaped, with
// OpenRouter's optional `reasoning` object added only when talking to OpenRouter.
type chatRequest struct {
	Model           string     `json:"model"`
	Reasoning       *reasoning `json:"reasoning,omitempty"`
	ReasoningEffort string     `json:"reasoning_effort,omitempty"`
	Messages        []message  `json:"messages"`
	MaxTokens       int        `json:"max_tokens,omitempty"`
}

type reasoning struct {
	Enabled bool `json:"enabled"`
}

type message struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// chatResponse represents a Chat Completions response
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error,omitempty"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage,omitempty"`
}

// debugResponse contains the full debug information for an AI call
type debugResponse struct {
	Timestamp    string         `json:"timestamp"`
	ImageHash    string         `json:"image_hash"`
	ImageName    string         `json:"image_name"`
	ImageSize    int            `json:"image_size_bytes"`
	Model        string         `json:"model"`
	Provider     string         `json:"provider"`
	Content      string         `json:"content"`
	ParsedColors map[string]any `json:"parsed_colors"`
	Usage        map[string]int `json:"usage,omitempty"`
	RawResponse  *chatResponse  `json:"raw_response"`
}

// saveDebugResponse saves the AI response to a debug file
func (a *Analyzer) saveDebugResponse(imageHash string, imageName string, imageSize int, apiResp *chatResponse, colors map[string]any) error {
	// Only save debug responses if explicitly enabled
	if os.Getenv("DEBUG_AI_RESPONSES") != "true" {
		return nil
	}

	// Create debug directory if it doesn't exist
	debugDir := "debug_responses"
	if err := os.MkdirAll(debugDir, 0755); err != nil {
		return fmt.Errorf("failed to create debug directory: %w", err)
	}

	// Prepare debug data
	timestamp := time.Now().Format("2006-01-02")
	debug := debugResponse{
		Timestamp:    time.Now().Format(time.RFC3339),
		ImageHash:    imageHash,
		ImageName:    imageName,
		ImageSize:    imageSize,
		Model:        a.model,
		Provider:     a.providerName(),
		ParsedColors: colors,
		RawResponse:  apiResp,
	}

	if len(apiResp.Choices) > 0 {
		debug.Content = apiResp.Choices[0].Message.Content
	}

	if apiResp.Usage != nil {
		debug.Usage = map[string]int{
			"prompt_tokens":     apiResp.Usage.PromptTokens,
			"completion_tokens": apiResp.Usage.CompletionTokens,
			"total_tokens":      apiResp.Usage.TotalTokens,
		}
	}

	// Marshal to pretty JSON
	jsonData, err := json.MarshalIndent(debug, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal debug data: %w", err)
	}

	// Write to file with timestamp, image name, and image hash
	// Sanitize image name for filename
	sanitizedName := regexp.MustCompile(`[^a-zA-Z0-9-_]`).ReplaceAllString(imageName, "_")
	if len(sanitizedName) > 50 {
		sanitizedName = sanitizedName[:50]
	}
	filename := filepath.Join(debugDir, fmt.Sprintf("%s_%s_%s.json", timestamp, sanitizedName, imageHash[:12]))
	if err := os.WriteFile(filename, jsonData, 0644); err != nil {
		return fmt.Errorf("failed to write debug file: %w", err)
	}

	slog.Info("Debug response saved", "filename", filename)
	return nil
}

// maxRetryTokens caps the budget of the one retry when an answer came back
// empty or truncated (see complete).
const maxRetryTokens = 32768

// complete sends one Chat Completions request and returns the assistant's
// message content together with the raw response.
//
// A reasoning model can spend the whole max_tokens budget on its reasoning and
// return empty content, or be cut off mid-answer with finish_reason "length".
// The color answer is a few tokens and the call is cached for the day, so an
// empty or truncated answer is retried once with twice the budget instead of
// failing the request.
func (a *Analyzer) complete(reqBody chatRequest) (string, *chatResponse, error) {
	content, resp, err := a.completeOnce(reqBody)
	if err != nil {
		return "", resp, err
	}

	truncated := resp != nil && len(resp.Choices) > 0 && resp.Choices[0].FinishReason == "length"
	if strings.TrimSpace(content) == "" || truncated {
		retry := reqBody
		retry.MaxTokens = reqBody.MaxTokens * 2
		if retry.MaxTokens > maxRetryTokens {
			retry.MaxTokens = maxRetryTokens
		}
		slog.Warn("AI answer was empty or truncated, retrying with a larger budget",
			"model", a.model, "finishReason", resp.Choices[0].FinishReason,
			"maxTokens", reqBody.MaxTokens, "retryMaxTokens", retry.MaxTokens)

		content, resp, err = a.completeOnce(retry)
		if err != nil {
			return "", resp, err
		}
		if strings.TrimSpace(content) == "" {
			return "", resp, fmt.Errorf("AI returned an empty answer (finish_reason %q)", resp.Choices[0].FinishReason)
		}
	}

	return content, resp, nil
}

// completeOnce is one HTTP round trip, no retries.
func (a *Analyzer) completeOnce(reqBody chatRequest) (string, *chatResponse, error) {
	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequest("POST", a.baseURL+"/chat/completions", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.apiKey)
	if a.isOpenRouter() {
		req.Header.Set("HTTP-Referer", "https://github.com/mgabor3141/dailyhues")
		req.Header.Set("X-Title", "dailyhues")
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("failed to send request to %s: %w", a.providerName(), err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("%s returned status %d: %s", a.providerName(), resp.StatusCode, string(body))
	}

	var apiResp chatResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return "", nil, fmt.Errorf("failed to parse response: %w", err)
	}

	if apiResp.Error != nil {
		return "", nil, fmt.Errorf("%s API error: %s (code: %s)", a.providerName(), apiResp.Error.Message, apiResp.Error.Code)
	}

	if len(apiResp.Choices) == 0 {
		return "", &apiResp, fmt.Errorf("no response from AI model")
	}

	return apiResp.Choices[0].Message.Content, &apiResp, nil
}

// maxTokens returns the call's token budget: the provider default, doubled
// while AI_REASONING_EFFORT is set, because a thinking model spends part of
// the budget on reasoning that never reaches the answer.
func (a *Analyzer) maxTokens(base int) int {
	if a.reasoning != "" {
		return base * 2
	}
	return base
}

// reasoningFields returns the reasoning knobs this provider understands:
// OpenRouter takes the `reasoning` object, everything else the plain
// `reasoning_effort` field.
func (a *Analyzer) reasoningFields() (*reasoning, string) {
	if a.isOpenRouter() {
		return &reasoning{Enabled: true}, ""
	}
	return nil, a.reasoning
}

// AnalyzeColors sends an image to the provider's vision model for color analysis
// Returns a map of named hex color codes suitable for theming
func (a *Analyzer) AnalyzeColors(imageData []byte, imageHash string, title string, copyright string) (map[string]any, error) {
	// Resize image to reduce token count
	resizedImage, err := a.resizeImage(imageData, 540)
	if err != nil {
		return nil, fmt.Errorf("failed to resize image: %w", err)
	}

	// Encode image as base64
	base64Image := base64.StdEncoding.EncodeToString(resizedImage)

	reasoningObj, effort := a.reasoningFields()

	reqBody := chatRequest{
		Model:           a.model,
		Reasoning:       reasoningObj,
		ReasoningEffort: effort,
		MaxTokens:       a.maxTokens(8192),
		Messages: []message{
			{
				Role: "user",
				Content: []contentPart{
					{
						Type: "image_url",
						ImageURL: &imageURL{
							URL: "data:image/jpeg;base64," + base64Image,
						},
					},
					{
						Type: "text",
						Text: colorAnalysisPrompt,
					},
				},
			},
		},
	}

	content, apiResp, err := a.complete(reqBody)
	if err != nil {
		return nil, err
	}

	// Parse the color array from the response
	colors, err := a.parseColorsFromResponse(content)
	if err != nil {
		return nil, fmt.Errorf("failed to parse colors: %w", err)
	}

	// Validate and normalize color values to prevent malformed data from reaching clients
	colors, err = ValidateColors(colors)
	if err != nil {
		return nil, fmt.Errorf("AI returned invalid color data: %w", err)
	}

	// Save debug response (log error but don't fail the request)
	if debugErr := a.saveDebugResponse(imageHash, title, len(imageData), apiResp, colors); debugErr != nil {
		slog.Error("Warning: Failed to save debug response", "error", debugErr)
	}

	return colors, nil
}

// TranslateMetadata sends a lightweight text-only request to translate/clean up
// the wallpaper title and copyright into a clean title and description in the
// given language. This is much cheaper than the image analysis call (no image tokens).
func (a *Analyzer) TranslateMetadata(title, copyright, language string) (*TranslationResult, error) {
	promptText := fmt.Sprintf(translationPrompt, language, title, copyright)

	reasoningObj, effort := a.reasoningFields()

	reqBody := chatRequest{
		Model:           a.model,
		Reasoning:       reasoningObj,
		ReasoningEffort: effort,
		MaxTokens:       a.maxTokens(2048),
		Messages: []message{
			{
				Role: "user",
				Content: []contentPart{
					{
						Type: "text",
						Text: promptText,
					},
				},
			},
		},
	}

	content, _, err := a.complete(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to send translation request: %w", err)
	}

	// Parse the JSON response
	parsed, err := a.parseColorsFromResponse(content)
	if err != nil {
		return nil, fmt.Errorf("failed to parse translation response: %w", err)
	}

	result := &TranslationResult{}
	if t, ok := parsed["title"].(string); ok {
		result.Title = t
	}
	if d, ok := parsed["description"].(string); ok {
		result.Description = d
	}

	if result.Title == "" {
		return nil, fmt.Errorf("AI did not return a title in translation response")
	}

	slog.Info("Translation complete", "language", language, "title", result.Title)

	return result, nil
}

// parseColorsFromResponse extracts named color codes and other values from the AI's response
// Returns a map with flexible value types to handle both strings (colors) and ints (angles) or other future types
func (a *Analyzer) parseColorsFromResponse(content string) (map[string]any, error) {
	// Try to parse as JSON object first
	var result map[string]any
	if err := json.Unmarshal([]byte(content), &result); err == nil {
		return result, nil
	}

	// If that fails, try to extract JSON object from the text
	// Use a more flexible regex that can handle nested structures and multiline JSON
	jsonObjectRegex := regexp.MustCompile(`(?s)\{[^{}]*(?:\{[^{}]*\}[^{}]*)*\}`)
	matches := jsonObjectRegex.FindStringSubmatch(content)
	if len(matches) > 0 {
		if err := json.Unmarshal([]byte(matches[0]), &result); err == nil {
			return result, nil
		}
	}

	return nil, fmt.Errorf("could not extract colors from response: %s", content)
}

// hexColorRegex matches a 6-digit hex color code like "#FF8800"
var hexColorRegex = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// ValidateColors checks that the AI-returned color map contains valid,
// well-formed values for gradient_from, gradient_to, and gradient_angle.
// It normalizes types (e.g. float64 angle → int) and returns an error if
// any required field is missing or cannot be fixed.
// Exported so it can also be used to validate cached entries on load.
func ValidateColors(colors map[string]any) (map[string]any, error) {
	// --- gradient_from ---
	from, err := extractHexColor(colors, "gradient_from")
	if err != nil {
		return nil, fmt.Errorf("gradient_from: %w", err)
	}
	colors["gradient_from"] = from

	// --- gradient_to ---
	to, err := extractHexColor(colors, "gradient_to")
	if err != nil {
		return nil, fmt.Errorf("gradient_to: %w", err)
	}
	colors["gradient_to"] = to

	// --- gradient_angle ---
	angle, err := extractAngle(colors, "gradient_angle")
	if err != nil {
		return nil, fmt.Errorf("gradient_angle: %w", err)
	}
	colors["gradient_angle"] = angle

	return colors, nil
}

// extractHexColor pulls a hex color string from the map, normalizing to uppercase "#RRGGBB".
// Handles: string "#abc123", string "abc123" (missing #), nil/null.
func extractHexColor(m map[string]any, key string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", fmt.Errorf("missing or null")
	}

	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("expected string, got %T", v)
	}

	s = strings.TrimSpace(s)

	// Add missing # prefix
	if len(s) == 6 && !strings.HasPrefix(s, "#") {
		s = "#" + s
	}

	s = strings.ToUpper(s)

	if !hexColorRegex.MatchString(s) {
		return "", fmt.Errorf("invalid hex color %q", s)
	}

	return s, nil
}

// extractAngle pulls a numeric angle (0–360) from the map.
// Handles: float64 (from JSON), json.Number, string "135", nil/null.
func extractAngle(m map[string]any, key string) (int, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, fmt.Errorf("missing or null")
	}

	switch val := v.(type) {
	case float64:
		return int(val), nil
	case int:
		return val, nil
	case json.Number:
		n, err := val.Int64()
		if err != nil {
			return 0, fmt.Errorf("not an integer: %w", err)
		}
		return int(n), nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil {
			return 0, fmt.Errorf("not a numeric string: %w", err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("unexpected type %T", v)
	}
}

// resizeImage resizes an image to a maximum height while maintaining aspect ratio
func (a *Analyzer) resizeImage(imageData []byte, maxHeight int) ([]byte, error) {
	// Decode image
	img, _, err := image.Decode(bytes.NewReader(imageData))
	if err != nil {
		return nil, fmt.Errorf("failed to decode image: %w", err)
	}

	// Get original dimensions
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()

	// If already smaller than max height, return original
	if height <= maxHeight {
		return imageData, nil
	}

	// Calculate new dimensions maintaining aspect ratio
	newHeight := maxHeight
	newWidth := (width * maxHeight) / height

	// Create new image with calculated dimensions
	resized := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))

	// Simple nearest-neighbor scaling
	for y := 0; y < newHeight; y++ {
		for x := 0; x < newWidth; x++ {
			srcX := (x * width) / newWidth
			srcY := (y * height) / newHeight
			resized.Set(x, y, img.At(srcX, srcY))
		}
	}

	// Encode to JPEG
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("failed to encode resized image: %w", err)
	}

	return buf.Bytes(), nil
}
