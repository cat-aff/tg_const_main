package vouchers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"brandbot/internal/periods"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func find(ctx context.Context, c *mongo.Collection, filter doc, opts *options.FindOptionsBuilder) ([]doc, error) {
	cur, err := c.Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	rows := []doc{}
	err = cur.All(ctx, &rows)
	return rows, err
}

func (s service) available(r *http.Request) (any, error) {
	return find(r.Context(), s.db.Collection(quizCollection), doc{"botId": r.PathValue("botId")}, options.Find().SetProjection(doc{"voucherHistory.allocationKey": 0}))
}

func (s service) quiz(r *http.Request) (any, error) {
	bot, quiz := r.URL.Query().Get("botId"), r.PathValue("quizId")
	if bot == "" {
		return nil, failure{400, "botId не указан"}
	}
	p := s.quizPool(bot, quiz)
	if r.Method == http.MethodDelete {
		n, err := p.remove(r.Context())
		return doc{"success": true, "message": fmt.Sprintf("Доступные промокоды для квиза %s удалены", quiz), "botId": bot, "quizId": quiz, "deletedCount": n}, err
	}
	rows, err := find(r.Context(), p.collection, p.filter, options.Find().SetProjection(codeFields))
	if err != nil {
		return nil, err
	}
	used, available := 0, 0
	for i, row := range rows {
		reserved := protected(row)
		if row["activated"] == true {
			used++
		} else if !reserved && !expired(row, true) {
			available++
		}
		out := doc{"code": row["code"], "user": web.String(row["activatedBy"]), "activated": row["activated"] == true, "protected": reserved, "expired": expired(row, true), "expiresAt": row["expiresAt"], "activatedBy": row["activatedBy"]}
		if at, ok := row["activatedAt"]; ok {
			out["activatedAt"] = at
		}
		rows[i] = out
	}
	return doc{"quizId": quiz, "hasPromoCodes": len(rows) > 0, "totalPromoCodes": len(rows), "availablePromoCodes": available, "usedPromoCodes": used, "promoCodesList": rows}, nil
}

func (s service) loyalty(r *http.Request) (any, error) {
	bot, period := r.PathValue("botId"), r.PathValue("period")
	p := s.loyaltyPool(bot, period)
	if r.Method == http.MethodDelete {
		// Preserve the legacy operation's scope. Studio only clears unused stock.
		_, err := p.collection.DeleteMany(r.Context(), p.filter)
		return doc{"success": true, "message": fmt.Sprintf("Промокоды для периода %s удалены", period)}, err
	}
	if periods.BuiltIn[period] == nil {
		return nil, failure{400, "Неверный период лояльности"}
	}
	fields := doc{"_id": 0, "code": 1, "activated": 1, "activatedBy": 1, "activatedAt": 1, "createdAt": 1, "expiresAt": 1}
	rows, err := find(r.Context(), p.collection, p.filter, options.Find().SetProjection(fields).SetSort(doc{"createdAt": -1}))
	if err != nil {
		return nil, err
	}
	used, stale := 0, 0
	for _, row := range rows {
		if expired(row, false) {
			stale++
		}
		if row["activated"] == true {
			used++
		}
	}
	return doc{"success": true, "period": period, "stats": doc{"total": len(rows), "available": len(rows) - used - stale, "expired": stale, "used": used}, "promoCodes": rows}, nil
}

// Legacy quiz CSV skips the first non-empty line. Loyalty CSV historically
// accepts headerless input and only skips a Code,User heading.
func parseCSV(reader io.Reader, quiz bool) ([]string, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 100<<20)
	header := quiz
	codes := []string{}
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\uFEFF"))
		if line == "" {
			continue
		}
		if header {
			header = false
			continue
		}
		if !quiz {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "code") && strings.Contains(lower, "user") {
				continue
			}
		}
		code, _, _ := strings.Cut(line, ",")
		if value := strings.TrimSpace(code); value != "" {
			codes = append(codes, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, failure{400, "Ошибка чтения файла"}
	}
	if len(codes) == 0 {
		return nil, failure{400, "Не найдено валидных промокодов"}
	}
	return codes, nil
}

type batch struct {
	saved               int
	duplicates, skipped []doc
}

func (b batch) response(total int) doc {
	return doc{"success": true, "skippedCodes": b.skipped, "skippedCodesCount": len(b.skipped), "duplicates": b.duplicates, "duplicatesCount": len(b.duplicates),
		"statistics": doc{"totalCodes": total, "savedCount": b.saved, "skippedCount": len(b.skipped), "skippedCodesCount": len(b.skipped), "duplicatesCount": len(b.duplicates),
			"successRate": int(math.Round(100 * float64(b.saved) / float64(total)))}}
}

func (p pool) importLoyalty(ctx context.Context, codes []string, a audit) (batch, error) {
	b := batch{duplicates: []doc{}, skipped: []doc{}}
	for _, code := range codes {
		filter := merge(p.filter, doc{"code": code})
		result, err := p.collection.UpdateOne(ctx, filter, doc{"$setOnInsert": merge(a.fields(), doc{"activated": false})}, options.UpdateOne().SetUpsert(true))
		if err != nil && !mongo.IsDuplicateKeyError(err) {
			return b, err
		}
		if err == nil && result.UpsertedCount == 1 {
			b.saved++
		} else {
			b.duplicates = append(b.duplicates, merge(filter, doc{"action": "skipped"}))
		}
	}
	return b, nil
}
func (p pool) importQuiz(ctx context.Context, codes []string, a audit) (batch, error) {
	b := batch{duplicates: []doc{}, skipped: []doc{}}
	// A replacement CSV must never extend the expiration of retained codes.
	if _, err := p.collection.DeleteMany(ctx, merge(p.unused(), doc{"code": doc{"$nin": codes}})); err != nil {
		return b, err
	}
	for _, code := range codes {
		filter := doc{"code": code}
		row := merge(p.filter, filter, a.fields(), doc{"activated": false, "studioImport": true})
		var previous doc
		err := p.collection.FindOneAndUpdate(ctx, merge(filter, p.statuses()["available"]), a.transfer(p.filter)).Decode(&previous)
		if err == nil {
			b.duplicates = append(b.duplicates, doc{"code": code, "existingBotId": previous["botId"], "existingQuizId": previous["quizId"], "newBotId": row["botId"], "newQuizId": row["quizId"], "action": "updated"})
			b.saved++
			continue
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return b, err
		}
		result, err := p.collection.UpdateOne(ctx, filter, doc{"$setOnInsert": row}, options.UpdateOne().SetUpsert(true))
		if err != nil && !mongo.IsDuplicateKeyError(err) {
			return b, err
		}
		if err == nil && result.UpsertedCount == 1 {
			b.saved++
		} else {
			b.skipped = append(b.skipped, doc{"code": code, "error": "Промокод уже выдан или удалён."})
		}
	}
	return b, nil
}
func (s service) upload(r *http.Request) (any, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 101<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return nil, failure{400, "Не удалось прочитать файл CSV."}
	}
	defer r.MultipartForm.RemoveAll()
	quiz := r.PathValue("period") == ""
	file, header, err := r.FormFile("promocodes")
	if err != nil && !quiz {
		file, header, err = r.FormFile("file")
	}
	if err != nil {
		return nil, failure{400, "Файл не был загружен"}
	}
	defer file.Close()
	if header.Size > 100<<20 || !strings.HasSuffix(header.Filename, ".csv") && header.Header.Get("Content-Type") != "text/csv" {
		return nil, failure{400, "Разрешены только CSV файлы до 100 МБ"}
	}
	codes, err := parseCSV(file, quiz)
	if err != nil {
		return nil, err
	}
	if quiz {
		bot, quizID := r.PostForm.Get("botId"), r.PostForm.Get("quizId")
		if !identifier.MatchString(bot) || !identifier.MatchString(quizID) {
			return nil, failure{400, "Не указан ID бота или квиза"}
		}
		p := s.quizPool(bot, quizID)
		a, err := s.begin(r, p, "replace", len(codes), nil)
		if err != nil {
			return nil, err
		}
		b, err := p.importQuiz(r.Context(), codes, a)
		if err = a.finish(r.Context(), int64(b.saved-len(b.duplicates)), int64(len(b.duplicates)), err); err != nil {
			return nil, err
		}
		return merge(b.response(len(codes)), doc{"message": fmt.Sprintf("Файл с промокодами успешно загружен для квиза %s", quizID), "filename": header.Filename,
			"quizId": quizID, "botId": bot, "count": b.saved, "skipped": len(b.skipped)}), nil
	}
	bot, period := r.PathValue("botId"), r.PathValue("period")
	cfg, err := s.config(r.Context(), bot)
	if err != nil {
		return nil, err
	}
	if web.Map(cfg["rewards"])[period] == nil {
		return nil, failure{400, "Неверный период лояльности"}
	}
	p := s.loyaltyPool(bot, period)
	a, err := s.begin(r, p, "import", len(codes), nil)
	if err != nil {
		return nil, err
	}
	b, err := p.importLoyalty(r.Context(), codes, a)
	if err = a.finish(r.Context(), int64(b.saved), 0, err); err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("Успешно добавлено %d новых промокодов для периода %s", b.saved, period)
	if len(b.duplicates) > 0 {
		msg += fmt.Sprintf(", пропущено дубликатов: %d", len(b.duplicates))
	}
	distribution := doc{"totalUsersChecked": 0, "usersEligible": 0, "promoCodesDistributed": 0, "errors": 0, "details": bson.A{}}
	if s.startJob != nil {
		distribution["job"], err = s.startJob(r.Context(), bot, period)
		if err != nil {
			return nil, err
		}
	}
	return merge(b.response(len(codes)), doc{"message": msg, "period": period, "totalCodes": b.saved, "autoDistribution": distribution}), nil
}
