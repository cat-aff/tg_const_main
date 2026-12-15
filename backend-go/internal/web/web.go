// Package web contains the shared HTTP and MongoDB boundary for the admin API.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func JSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, bson.M{"error": message})
}

func Decode(r *http.Request, target any, maxBytes int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBytes))
	if err := dec.Decode(target); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid request body")
	}
	return nil
}
func Read(r *http.Request) (bson.M, error) {
	var m bson.M
	err := Decode(r, &m, 100<<20)
	if err == nil && m == nil {
		err = errors.New("expected object")
	}
	return m, err
}

func String(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bson.ObjectID:
		return x.Hex()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int, int32, int64, uint, uint32, uint64, bool, json.Number:
		return fmt.Sprint(x)
	}
	return ""
}
func Int(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case bson.DateTime:
		return int64(n)
	}
	n, err := strconv.ParseInt(String(v), 10, 64)
	if err != nil {
		return 0
	}
	return n
}
func Map(v any) bson.M {
	switch m := v.(type) {
	case bson.M:
		return m
	case map[string]any:
		return bson.M(m)
	case bson.D:
		r := bson.M{}
		for _, p := range m {
			r[p.Key] = p.Value
		}
		return r
	}
	return nil
}
func List(v any) []any {
	switch a := v.(type) {
	case []any:
		return a
	case bson.A:
		return []any(a)
	case []bson.M:
		result := make([]any, len(a))
		for i, m := range a {
			result[i] = m
		}
		return result
	case []string:
		result := make([]any, len(a))
		for i, m := range a {
			result[i] = m
		}
		return result
	}
	return nil
}
