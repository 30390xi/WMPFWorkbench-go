package catalog

import (
	"encoding/json"
	"testing"
)

// The CGI states its answer as JSON text inside data: the rows come from the
// object that text holds, and a rejection without rows is an error.
func TestParseWeChatSearchReadsDataText(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		"searchid": "1144.7",
		"app_card_list": []map[string]any{
			{"appid": "wx5e68e2e9055b6ebb", "app_nick_name": "柿子记账", "app_user_name": "gh_1bc34a826db6@app", "content_desc": "3秒快速记账"},
			{"card_type": 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(map[string]any{"errcode": 0, "data": string(data)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := ParseWeChatSearch(answer, "记账")
	if err != nil {
		t.Fatal(err)
	}
	if result.SearchID != "1144.7" || result.Total != 1 || len(result.Applets) != 1 {
		t.Fatalf("parsed %+v", result)
	}
	if app := result.Applets[0]; app.AppID != "wx5e68e2e9055b6ebb" || app.Name != "柿子记账" || app.Username != "gh_1bc34a826db6@app" || app.Desc != "3秒快速记账" {
		t.Fatalf("applet %+v", app)
	}
	if _, err := ParseWeChatSearch([]byte(`{"errcode":-12003,"errmsg":"invalid api_name"}`), "记账"); err == nil {
		t.Fatal("a rejected search without rows is an error")
	}
}
