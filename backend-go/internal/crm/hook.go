package crm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var eventID = regexp.MustCompile(`^[a-zA-Z0-9._:-]{8,128}$`)

// draftHook has its own narrowly scoped authentication. It accepts only a
// completed local giveaway, never external recipients or a dispatch command.
func (s *Service) draftHook(w http.ResponseWriter, r *http.Request) {
	if len(s.secret) < 32 {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil {
		invalid(w)
		return
	}
	timestamp := r.Header.Get("X-Approver-Timestamp")
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	signature, parseErr := hex.DecodeString(r.Header.Get("X-Approver-Signature"))
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	at := now().Unix()
	if err != nil || parseErr != nil || unix < at-300 || unix > at+300 || !hmac.Equal(signature, mac.Sum(nil)) {
		web.Error(w, 401, "Неверная подпись.")
		return
	}
	var payload struct{ EventID, BotID, GiveawayID, Text string }
	if json.Unmarshal(body, &payload) != nil || !eventID.MatchString(payload.EventID) || payload.BotID == "" {
		invalid(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	event := "approver:" + payload.EventID
	if err := s.jobs.FindOne(ctx, doc{"eventId": event}).Err(); err == nil {
		web.Error(w, 409, "Событие уже принято.")
		return
	}
	result, err := s.prepare(ctx, payload.BotID, "approver", event, compose{Segment: "winners", Value: payload.GiveawayID, Text: payload.Text})
	if mongo.IsDuplicateKeyError(err) {
		web.Error(w, 409, "Событие уже принято.")
		return
	}
	if err == errInvalid {
		invalid(w)
		return
	}
	if failed(w, err) {
		return
	}
	if result.Total == 0 {
		web.Error(w, 422, "Нет получателей.")
		return
	}
	web.JSON(w, 201, doc{"id": result.ID, "status": "draft"})
}
