package approver

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

func str(v any) string                  { s, _ := v.(string); return s }
func (c *client) allows(id string) bool { _, ok := c.channels[id]; return ok }

func (c *client) discover(ctx context.Context) error {
	c.discoveryMu.Lock()
	defer c.discoveryMu.Unlock()
	if c.tools != nil {
		return nil
	}
	if err := c.initialize(ctx); err != nil {
		return err
	}
	result, err := c.rpc(ctx, "tools/list", doc{})
	if err != nil {
		return err
	}
	c.tools = map[string]bool{}
	for _, v := range web.List(result["tools"]) {
		tool := web.Map(v)
		name := str(tool["name"])
		c.tools[name] = true
		if name == "referral_links_list" {
			properties := web.Map(web.Map(tool["inputSchema"])["properties"])
			c.searchQuery = properties["q"] != nil
		}
	}
	return nil
}

func (c *client) call(ctx context.Context, name string, args doc) (doc, error) {
	if err := c.initialize(ctx); err != nil {
		return nil, err
	}
	result, err := c.rpc(ctx, "tools/call", doc{"name": name, "arguments": args})
	if err != nil {
		return nil, err
	}
	if result["isError"] == true {
		if content := web.List(result["content"]); len(content) > 0 {
			var detail struct {
				Code string `json:"code"`
			}
			if json.Unmarshal([]byte(str(web.Map(content[0])["text"])), &detail) == nil {
				switch detail.Code {
				case "not_found":
					return nil, failure(404, "Реферальне посилання більше недоступне в ApproverBot.")
				case "forbidden":
					return nil, failure(403, "Доступ до посилання ApproverBot обмежено.")
				}
			}
		}
		return nil, failure(503, "Не вдалося отримати посилання з ApproverBot.")
	}
	data := web.Map(result["structuredContent"])
	if data == nil {
		return nil, malformed
	}
	return data, nil
}

func (c *client) check(ctx context.Context) (map[string]string, error) {
	if err := c.discover(ctx); err != nil {
		return nil, err
	}
	if !c.tools["referral_links_list"] || !c.tools["referral_link_get"] {
		return nil, failure(422, "Ключу потрібні права referral_links_list і referral_link_get.")
	}
	if !c.tools["mcp_capabilities_get"] {
		if len(c.channels) == 0 {
			return nil, failure(422, "Вкажіть ID каналів або надайте ключу право mcp_capabilities_get.")
		}
		for id := range c.channels {
			if _, err := c.call(ctx, "referral_links_list", doc{"chat_id": id, "limit": 1}); err != nil {
				return nil, err
			}
		}
		return c.channels, nil
	}
	result, err := c.call(ctx, "mcp_capabilities_get", doc{})
	if err != nil {
		return nil, err
	}
	granted := map[string]string{}
	for _, item := range web.List(result["channels"]) {
		if id := str(item); channelPattern.MatchString(id) {
			granted[id] = id
		}
	}
	if len(granted) == 0 {
		return nil, failure(422, "У ключа ApproverBot немає доступних каналів.")
	}
	if len(c.channels) == 0 {
		return granted, nil
	}
	for id := range c.channels {
		if granted[id] == "" {
			return nil, failure(422, "Ключ ApproverBot не має доступу до одного або кількох указаних каналів.")
		}
	}
	return c.channels, nil
}

func (c *client) loadTitles(ctx context.Context) error {
	if err := c.discover(ctx); err != nil {
		return err
	}
	if !c.tools["dataset_catalog"] {
		return nil
	}
	updated := map[string]string{}
	args := doc{"limit": 100}
	for range 10 {
		result, err := c.call(ctx, "dataset_catalog", args)
		if err != nil {
			return err
		}
		if web.List(result["channels"]) == nil {
			return malformed
		}
		for _, row := range web.List(result["channels"]) {
			ch := web.Map(row)
			id, name := str(ch["chat_id"]), strings.TrimSpace(str(ch["title"]))
			if c.allows(id) && name != "" {
				updated[id] = name
			}
		}
		next := result["channels_next_after_id"]
		if next == nil || next == "" {
			c.titles = updated
			return nil
		}
		if !channelPattern.MatchString(str(next)) || next == args["after_chat_id"] {
			return malformed
		}
		args["after_chat_id"] = next
	}
	return malformed
}

func (c *client) list(ctx context.Context) []doc {
	c.catalogMu.Lock()
	defer c.catalogMu.Unlock()
	if len(c.channels) > 0 && !time.Now().Before(c.nextCatalog) {
		delay := refresh
		if err := c.loadTitles(ctx); err != nil {
			delay = time.Minute
		}
		c.nextCatalog = time.Now().Add(delay)
	}
	rows := make([]doc, 0, len(c.channels))
	for id, name := range c.channels {
		if title := c.titles[id]; title != "" {
			name = title
		}
		rows = append(rows, doc{"id": id, "name": name})
	}
	order := collate.New(language.Ukrainian, collate.Loose, collate.Numeric)
	sort.Slice(rows, func(i, j int) bool {
		cmp := order.CompareString(str(rows[i]["name"]), str(rows[j]["name"]))
		if cmp == 0 {
			return str(rows[i]["id"]) < str(rows[j]["id"])
		}
		return cmp < 0
	})
	return rows
}

func short(s string) string {
	if len(s) <= 500 {
		return s
	}
	units := 0
	for i, r := range s {
		units++
		if r > 0xffff {
			units++
		}
		if units > 500 {
			return s[:i]
		}
	}
	return s
}

type item struct {
	Chat        string `json:"chatId"`
	ID          string `json:"linkId"`
	Name        string `json:"name"`
	Description string `json:"description"`
	URL         string `json:"url"`
}

func parseItem(row doc, chat string) (item, error) {
	id := str(row["referral_link_id"])
	if str(row["chat_id"]) != chat || !linkPattern.MatchString(id) {
		return item{}, malformed
	}
	name, description := web.String(row["name"]), web.String(row["description"])
	if name == "" {
		name = description
	}
	if name == "" {
		name = id
	}
	return item{chat, id, short(name), short(description), str(row["url"])}, nil
}

func (c *client) get(ctx context.Context, chat, id string) (item, error) {
	if !c.allows(chat) {
		return item{}, notAllowed
	}
	if !linkPattern.MatchString(id) {
		return item{}, failure(400, "Некоректний ID посилання.")
	}
	row, err := c.call(ctx, "referral_link_get", doc{"chat_id": chat, "referral_link_id": id})
	if err != nil {
		return item{}, err
	}
	link, err := parseItem(row, chat)
	if err == nil && link.ID != id {
		return item{}, failure(503, "ApproverBot повернув інше посилання.")
	}
	return link, err
}

func (i item) matches(terms []string) bool {
	text := strings.ToLower(i.Name + " " + i.Description + " " + i.URL)
	for _, term := range terms {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return true
}

func (c *client) search(ctx context.Context, body doc) (doc, error) {
	chat := str(body["chatId"])
	if !c.allows(chat) {
		return nil, notAllowed
	}
	rawQuery, hasQuery := body["q"]
	query, ok := rawQuery.(string)
	cursor, hasCursor := body["cursor"]
	if hasQuery && !ok || telegram.UTF16Length(query) > 200 || hasCursor && !linkPattern.MatchString(str(cursor)) {
		return nil, failure(400, "Некоректні параметри пошуку.")
	}
	args := doc{"chat_id": chat, "limit": 25}
	var terms []string
	if query != "" {
		if err := c.discover(ctx); err != nil {
			return nil, err
		}
		if c.searchQuery {
			args["q"] = query
		} else {
			terms = strings.Fields(strings.ToLower(query))
		}
	}
	output := doc{"items": []item{}}
	for range 3 {
		if cursor != nil {
			args["after_id"] = cursor
		}
		data, err := c.call(ctx, "referral_links_list", args)
		if err != nil {
			return nil, err
		}
		if web.List(data["items"]) == nil {
			return nil, malformed
		}
		rows := []item{}
		for _, raw := range web.List(data["items"]) {
			link, err := parseItem(web.Map(raw), chat)
			if err != nil {
				return nil, err
			}
			if len(terms) == 0 || link.matches(terms) {
				rows = append(rows, link)
			}
		}
		output["items"] = rows
		cursor, hasCursor = data["next_after_id"]
		if hasCursor {
			output["nextCursor"] = cursor
		} else {
			delete(output, "nextCursor")
		}
		if cursor == nil || cursor == "" || len(rows) > 0 {
			break
		}
		if !linkPattern.MatchString(str(cursor)) {
			return nil, malformed
		}
	}
	return output, nil
}
