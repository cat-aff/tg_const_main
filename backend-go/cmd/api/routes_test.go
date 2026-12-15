package main

import (
	"context"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Verify actual ServeMux registrations without opening a socket or calling Mongo.
func TestRouteInventory(t *testing.T) {
	c, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1/test"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect(context.Background())
	app := routes(t.Context(), c.Database("test"), nil, config{secret: strings.Repeat("x", 32), uploads: t.TempDir()})
	inventory, err := os.ReadFile("../../contracts/node-routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	goParam := regexp.MustCompile(`\{[^/{}]+\}`)
	nodeParam := regexp.MustCompile(`:[^/]+`)
	for _, line := range strings.Split(string(inventory), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "TELEGRAM ") || seen[line] {
			continue
		}
		seen[line] = true
		method, path, _ := strings.Cut(line, " ")
		parts := strings.Split(path, "/")
		for i, s := range parts {
			if strings.HasPrefix(s, ":") {
				parts[i] = "sample"
			}
		}
		_, pattern := app.mux.Handler(httptest.NewRequest(method, strings.Join(parts, "/"), nil))
		if goParam.ReplaceAllString(pattern, "{}") != nodeParam.ReplaceAllString(line, "{}") {
			t.Errorf("expected %s, matched %q", line, pattern)
		}
	}
	if len(seen) != 104 {
		t.Errorf("unexpected inventory size %d", len(seen))
	}
}
