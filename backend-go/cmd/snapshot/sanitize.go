package main

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var (
	secretField   = regexp.MustCompile("(?i)^(?:bot.?token|telegram.?token|token|access.?token|refresh.?token|password(?:.?hash)?|secret|client.?secret|session.?secret|api.?key|webhook.?secret|encrypted.?key|bearer(?:.?token)?|authorization|csrf.?token)$")
	telegramToken = regexp.MustCompile("[0-9]{5,20}:[A-Za-z0-9_-]{20,100}")
)

type sanitizer struct {
	aliases map[string]string
	tokens  *strings.Replacer
}

func loadFilter(ctx context.Context, bots *mongo.Collection) (*sanitizer, error) {
	cursor, err := bots.Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"token": 1}).SetSort(bson.M{"_id": 1}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	aliases, tokens := map[string]string{}, map[string]string{}
	var keys []string
	for cursor.Next(ctx) {
		alias := "test-" + strconv.Itoa(len(aliases)+1)
		aliases[cursor.Current.Lookup("_id").String()] = alias
		if token, ok := cursor.Current.Lookup("token").StringValueOK(); ok && token != "" {
			keys = append(keys, token)
			tokens[token] = alias
		}
	}
	if err = cursor.Err(); err != nil {
		return nil, err
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	var pairs []string
	for _, key := range keys {
		pairs = append(pairs, key, tokens[key])
	}
	return &sanitizer{aliases, strings.NewReplacer(pairs...)}, nil
}

func (s *sanitizer) replace(text string) string {
	text = s.tokens.Replace(text)
	if strings.Contains(text, ":") {
		return telegramToken.ReplaceAllString(text, "test-redacted")
	}
	return text
}

// Decode documents as ordered BSON, preserving numeric types, dates and IDs.
func (s *sanitizer) clean(value any, stripSecrets bool) any {
	switch v := value.(type) {
	case string:
		return s.replace(v)
	case bson.A:
		for i, item := range v {
			v[i] = s.clean(item, stripSecrets)
		}
	case bson.D:
		clean := v[:0]
		for _, field := range v {
			if stripSecrets && secretField.MatchString(field.Key) {
				continue
			}
			clean = append(clean, bson.E{Key: s.replace(field.Key), Value: s.clean(field.Value, stripSecrets)})
		}
		return clean
	}
	return value
}

func (s *sanitizer) document(name string, raw bson.Raw) (bson.D, error) {
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	doc = s.clean(doc, true).(bson.D)
	switch name {
	case "bots":
		alias := s.aliases[raw.Lookup("_id").String()]
		if alias == "" {
			return nil, errors.New("bot list changed during export")
		}
		doc = append(doc, bson.E{Key: "token", Value: alias})
	case "adminaccounts":
		clean := doc[:0]
		for _, field := range doc {
			switch field.Key {
			case "sessionVersion", "isActive", "mustChangePassword":
				continue
			}
			clean = append(clean, field)
		}
		doc = append(clean, bson.E{Key: "isActive", Value: false}, bson.E{Key: "mustChangePassword", Value: true})
	}
	return doc, nil
}
