package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

var ErrSessionExpired = errors.New("the service no longer accepts this session")

// ParseWeChatSearch reads the CGI answer into result rows. The answer is
// JSON, possibly behind protobuf framing; its app_card_list is the rows.
// A session the service no longer accepts reports ErrSessionExpired.
func ParseWeChatSearch(answer []byte, keyword string) (*WechatSearchResult, error) {
	doc, err := wxAnswerObject(answer)
	if err != nil {
		return nil, err
	}
	if wxSessionRejected(doc) {
		return nil, ErrSessionExpired
	}
	result := &WechatSearchResult{
		Keyword:  keyword,
		SearchID: strVal(wxValue(doc, "searchid")),
		Applets:  []WechatApplet{},
	}
	cards, _ := wxValue(doc, "app_card_list").([]any)
	for _, card := range cards {
		m, ok := card.(map[string]any)
		if !ok {
			continue
		}
		app := WechatApplet{
			AppID:    firstNonEmpty(m, "appid", "app_id", "appId"),
			Name:     firstNonEmpty(m, "nick_name", "app_nick_name", "nickname", "name"),
			Username: firstNonEmpty(m, "user_name", "app_user_name", "username"),
			Desc:     firstNonEmpty(m, "content_desc", "description", "desc"),
			Icon:     firstNonEmpty(m, "app_icon_url", "icon_url", "icon"),
			Refer:    firstNonEmpty(m, "refer_msg", "refer_text"),
		}
		if app.AppID == "" {
			continue
		}
		result.Applets = append(result.Applets, app)
	}
	result.Total = len(result.Applets)
	if len(result.Applets) == 0 {
		if code := intVal(wxValue(doc, "errcode")); code != 0 {
			return nil, fmt.Errorf("search rejected; errcode=%d errmsg=%s", code, strVal(wxValue(doc, "errmsg")))
		}
	}
	return result, nil
}

// wxSessionRejected reports an answer that says its session is no longer
// accepted: the session field names it, or a return code is one of the
// codes the service answers such a session.
func wxSessionRejected(doc map[string]any) bool {
	switch strVal(wxValue(doc, "session")) {
	case "expired", "-2", "-14":
		return true
	}
	for _, key := range []string{"ret", "errcode", "err_code"} {
		switch intVal(wxValue(doc, key)) {
		case -2, -14, -10005:
			return true
		}
	}
	return false
}

// wxAnswerObject reads the JSON object of an answer. Behind protobuf framing
// the first byte opening a complete object is the answer's; a data string
// holding JSON text is read as the object it holds.
func wxAnswerObject(answer []byte) (map[string]any, error) {
	raw := bytes.TrimSpace(answer)
	for i, b := range raw {
		if b != '{' {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw[i:], &doc); err == nil && doc != nil {
			if text, ok := doc["data"].(string); ok {
				var inner map[string]any
				if json.Unmarshal([]byte(text), &inner) == nil {
					doc["data"] = inner
				}
			}
			return doc, nil
		}
	}
	return nil, fmt.Errorf("the search answer is not JSON (%d bytes)", len(answer))
}

// wxValue returns the first value stored under key, outermost level first.
func wxValue(doc map[string]any, key string) any {
	if value, ok := doc[key]; ok {
		return value
	}
	for _, value := range doc {
		if nested, ok := value.(map[string]any); ok {
			if found := wxValue(nested, key); found != nil {
				return found
			}
		}
	}
	return nil
}
