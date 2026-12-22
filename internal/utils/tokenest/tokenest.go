// Package tokenest 按 DeepSeek 官方文档给出的换算比例估算请求的输入 Token 数。
// 规则来源: https://api-docs.deepseek.com/zh-cn/quick_start/token_usage/
//   - 1 个英文字符 ≈ 0.3 个 token
//   - 1 个中文字符 ≈ 0.6 个 token
//   - 图片按官方「图片 Token 计算器」的缩放与 patch 规则估算
//
// 估算值仅用于路由阶段判断上下文上限，实际用量以模型返回的 usage 为准。
package tokenest

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/looplj/axonhub/llm"
)

const (
	// 每条消息附加的固定开销，覆盖角色标记与对话模板分隔符。
	perMessageOverhead = 4
	// 每个工具调用附加的固定开销。
	perToolCallOverhead = 4
)

// EstimateText 按 DeepSeek 文档比例估算文本 token 数：
// 中文字符（汉字、日文假名、韩文音节及全角/CJK 标点）按 0.6，其余字符（英文字母、数字、符号、空白等）按 0.3。
// 内部使用整数累加避免长文本浮点精度漂移，最后向上取整。
func EstimateText(text string) int {
	if text == "" {
		return 0
	}
	var cjk, other int64
	for _, r := range text {
		if isCJKRune(r) {
			cjk++
		} else {
			other++
		}
	}
	// (cjk*0.6 + other*0.3) 向上取整
	return int((cjk*6 + other*3 + 9) / 10)
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r) ||
		(r >= 0x3000 && r <= 0x303F) || // CJK 标点
		(r >= 0xFF00 && r <= 0xFFEF) || // 全角字符与标点
		(r >= 0xFE30 && r <= 0xFE4F) // CJK 兼容形式
}

// EstimateJSON 估算一段 JSON 文本（如工具参数 schema）的 token 数。
func EstimateJSON(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	return EstimateText(string(raw))
}

// EstimateRequest 估算统一格式请求的输入上下文 token 数。
// 覆盖消息正文、思维链文本、工具调用、工具定义、输出格式约束等；
// 图片按图片 Token 计算器单独估算，不会把 base64 字符串当成普通文本计算。
func EstimateRequest(req *llm.Request) int {
	if req == nil {
		return 0
	}
	total := 0
	for i := range req.Messages {
		total += estimateMessage(&req.Messages[i])
	}
	for i := range req.Tools {
		total += estimateTool(&req.Tools[i])
	}
	if req.ToolChoice != nil {
		if b, err := json.Marshal(req.ToolChoice); err == nil {
			total += EstimateText(string(b))
		}
	}
	if req.ResponseFormat != nil {
		total += EstimateText(req.ResponseFormat.Type) + EstimateJSON(req.ResponseFormat.JSONSchema)
	}
	if req.Stop != nil {
		if b, err := json.Marshal(req.Stop); err == nil {
			total += EstimateText(string(b))
		}
	}
	return total
}

func estimateMessage(msg *llm.Message) int {
	n := perMessageOverhead
	n += EstimateText(msg.Role)
	if msg.Name != nil {
		n += EstimateText(*msg.Name)
	}
	if msg.ToolCallID != nil {
		n += EstimateText(*msg.ToolCallID)
	}
	if msg.ToolCallName != nil {
		n += EstimateText(*msg.ToolCallName)
	}
	n += estimateContent(msg.Content)
	for i := range msg.ToolCalls {
		tc := &msg.ToolCalls[i]
		n += perToolCallOverhead
		n += EstimateText(tc.ID) + EstimateText(tc.Function.Name) + EstimateText(tc.Function.Arguments)
		if tc.ResponseCustomToolCall != nil {
			n += EstimateText(tc.ResponseCustomToolCall.Name) + EstimateText(tc.ResponseCustomToolCall.Input)
		}
	}
	// 出站转换器对 ReasoningContent 与 Reasoning 二选一发送（前者优先，后者兜底），估算同样只计一次。
	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		n += EstimateText(*msg.ReasoningContent)
	} else if msg.Reasoning != nil {
		n += EstimateText(*msg.Reasoning)
	}
	for _, item := range msg.ReasoningItems {
		n += EstimateText(item.Content)
	}
	if msg.RedactedReasoningContent != nil && *msg.RedactedReasoningContent != "" {
		n += estimateEncrypted(*msg.RedactedReasoningContent)
	}
	n += EstimateText(msg.Refusal)
	for _, res := range msg.InlineToolResults {
		n += EstimateText(res.ToolCallID) + EstimateText(res.Output) + perToolCallOverhead
	}
	return n
}

func estimateContent(c llm.MessageContent) int {
	n := 0
	if c.Content != nil {
		n += EstimateText(*c.Content)
	}
	for i := range c.MultipleContent {
		part := &c.MultipleContent[i]
		if part.Text != nil {
			n += EstimateText(*part.Text)
		}
		if part.ImageURL != nil {
			detail := ""
			if part.ImageURL.Detail != nil {
				detail = *part.ImageURL.Detail
			}
			n += imageTokensFromURL(part.ImageURL.URL, detail)
		}
		if part.Document != nil {
			n += estimateDocument(part.Document)
		}
		if part.InputAudio != nil {
			// 音频按解码后字节数粗略折算（不将 base64 当文本计算）。
			n += estimateBinaryPayload(part.InputAudio.Data, part.InputAudio.URL) / 32
		}
		if part.Compact != nil {
			n += estimateEncrypted(part.Compact.EncryptedContent)
		}
	}
	return n
}

func estimateTool(tool *llm.Tool) int {
	n := perMessageOverhead
	n += EstimateText(tool.Type)
	n += EstimateText(tool.Function.Name) + EstimateText(tool.Function.Namespace) + EstimateText(tool.Function.Description)
	n += EstimateJSON(tool.Function.Parameters) + EstimateJSON(tool.Function.ParametersJsonSchema)
	if tool.ResponseCustomTool != nil {
		n += EstimateText(tool.ResponseCustomTool.Name) + EstimateText(tool.ResponseCustomTool.Description)
		if tool.ResponseCustomTool.Format != nil {
			n += EstimateText(tool.ResponseCustomTool.Format.Definition)
		}
	}
	if b, err := json.Marshal(tool); err == nil {
		// 其他类型的工具（web_search、image_generation 等）配置也可能带较长文本参数。
		n += EstimateText(string(b)) / 4
	}
	return n
}

func estimateDocument(doc *llm.DocumentURL) int {
	if doc.URL != "" && strings.HasPrefix(doc.URL, "data:") {
		return estimateBinaryPayload(doc.URL[strings.IndexByte(doc.URL, ','):], "")/100 + EstimateText(doc.Filename)
	}
	return EstimateText(doc.URL) + EstimateText(doc.Filename) + EstimateText(doc.FileID) + 256
}

func estimateBinaryPayload(data, rawURL string) int {
	payload := data
	if payload == "" && strings.HasPrefix(rawURL, "data:") {
		if comma := strings.IndexByte(rawURL, ','); comma >= 0 {
			payload = rawURL[comma+1:]
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(payload); err == nil {
		return len(decoded)
	}
	return int(float64(len(payload)) * 0.75)
}

func estimateEncrypted(s string) int {
	if s == "" {
		return 0
	}
	// 加密块为 base64 编码的高熵数据，约每 4 个 base64 字符对应 3 字节，每字节约 0.5 token。
	return int(float64(estimateBinaryPayload(s, "")) * 0.5)
}

// EstimateRawBody 在入站转换器解析失败时的兜底估算：直接遍历原始 JSON，
// 提取所有文本字符串并按文本比例估算，图片/文档字段按对应模态估算，避免把 base64 数据当文本。
func EstimateRawBody(body []byte) int {
	if len(body) == 0 {
		return 0
	}
	var root any
	if err := json.Unmarshal(body, &root); err != nil {
		// JSON 解析失败时退化为纯文本估算。
		return EstimateText(string(body))
	}
	return estimateJSONValue(root, "")
}

func estimateJSONValue(v any, key string) int {
	switch val := v.(type) {
	case string:
		if strings.HasPrefix(val, "data:") {
			return imageTokensFromURL(val, "")
		}
		return EstimateText(val)
	case []any:
		n := 0
		for _, item := range val {
			n += estimateJSONValue(item, key)
		}
		return n
	case map[string]any:
		n := perMessageOverhead
		// Anthropic 风格的媒体块 {"type":"image","source":{"type":"base64","data":"...","media_type":"..."}}。
		if src, ok := val["source"].(map[string]any); ok {
			if data, ok := src["data"].(string); ok && data != "" {
				return n + imageTokensFromBytesFromBase64(data)
			}
			if u, ok := src["url"].(string); ok && u != "" {
				if strings.HasPrefix(u, "data:") {
					return n + imageTokensFromURL(u, "")
				}
				return n + imgFallback
			}
		}
		for k, child := range val {
			// 签名类字段是协议透传的加密/签名字符串，不按普通文本计入。
			if k == "signature" || k == "thinking_signature" {
				continue
			}
			// JSON Schema 的字段名本身也会进入上下文。
			if key == "properties" {
				n += EstimateText(k)
			}
			n += estimateJSONValue(child, k)
		}
		return n
	default:
		return 0
	}
}

func imageTokensFromBytesFromBase64(b64 string) int {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return imgFallback
	}
	return imageTokensFromBytes(data, "")
}
