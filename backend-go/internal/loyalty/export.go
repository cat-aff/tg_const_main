package loyalty

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"brandbot/internal/periods"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

var formulaCell = regexp.MustCompile(`^[\t\r\n ]*[=+@-]`)

func csvRow(out *strings.Builder, cells ...any) {
	for i, cell := range cells {
		if i > 0 {
			out.WriteByte(',')
		}
		text := web.String(cell)
		out.WriteByte('"')
		if formulaCell.MatchString(text) {
			out.WriteByte('\'')
		}
		out.WriteString(strings.ReplaceAll(text, `"`, `""`))
		out.WriteByte('"')
	}
}

func csvDate(value any) string {
	t := loyaltyDate(value)
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
func yes(v any) string {
	if v == true {
		return "Да"
	}
	return "Нет"
}

func (s *Service) export(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	id := r.PathValue("botId")
	csv, err := s.loyaltyCSV(ctx, id)
	if errors.Is(err, mongo.ErrNoDocuments) {
		web.Error(w, 404, "Бот не найден.")
		return
	}
	if err != nil {
		web.Error(w, 503, "Не удалось создать отчёт")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="loyalty-stats-`+url.PathEscape(id)+`.csv"`)
	_, _ = io.WriteString(w, csv)
}

type allocation struct {
	user   int64
	period string
}

func (s *Service) loyaltyCSV(ctx context.Context, id string) (string, error) {
	if err := s.db.Collection("bots").FindOne(ctx, bson.M{"id": id}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err(); err != nil {
		return "", err
	}
	group, query := errgroup.WithContext(ctx)
	codes := s.db.Collection("loyaltypromocodes")
	assigned := map[allocation]string{}
	counts := map[string]bson.M{}
	var cfg bson.M
	group.Go(func() error {
		err := s.db.Collection("loyaltyconfigs").FindOne(query, bson.M{"botId": id}).Decode(&cfg)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil
		}
		return err
	})
	group.Go(func() error {
		opts := options.Find().SetSort(bson.D{{Key: "activatedAt", Value: 1}, {Key: "_id", Value: 1}}).SetProjection(bson.M{"activatedBy": 1, "period": 1, "code": 1, "_id": 0})
		cursor, err := codes.Find(query, bson.M{"botId": id, "activated": true}, opts)
		if err != nil {
			return err
		}
		defer cursor.Close(query)
		for cursor.Next(query) {
			var v bson.M
			if err = cursor.Decode(&v); err != nil {
				return err
			}
			key := allocation{web.Int(v["activatedBy"]), web.String(v["period"])}
			if _, exists := assigned[key]; !exists {
				assigned[key] = web.String(v["code"])
			}
		}
		return cursor.Err()
	})
	group.Go(func() error {
		pipeline := bson.A{
			bson.M{"$match": bson.M{"botId": id}},
			bson.M{"$group": bson.M{"_id": "$period", "total": bson.M{"$sum": 1}, "used": bson.M{"$sum": bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{"$activated", true}}, 1, 0}}}}},
		}
		cursor, err := codes.Aggregate(query, pipeline)
		if err != nil {
			return err
		}
		var rows []bson.M
		if err = cursor.All(query, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			counts[web.String(row["_id"])] = row
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		return "", err
	}
	all := periods.All(cfg)
	ids := orderedPeriods(all)
	var out strings.Builder
	out.WriteString("\ufeff")
	header := []any{"ID пользователя", "Имя пользователя", "Имя", "Фамилия", "Дата подписки", "Дата первой подписки", "Подписан"}
	for _, period := range ids {
		header = append(header, period+" Награда", period+" Промокод")
	}
	csvRow(&out, header...)
	fields := bson.M{"userId": 1, "username": 1, "firstName": 1, "lastName": 1, "subscribedAt": 1, "firstSubscribedAt": 1, "isSubscribed": 1, "_id": 0}
	users, err := s.db.Collection("users").Find(ctx, bson.M{"botId": id}, options.Find().SetProjection(fields))
	if err != nil {
		return "", err
	}
	defer users.Close(ctx)
	for users.Next(ctx) {
		var u bson.M
		if err = users.Decode(&u); err != nil {
			return "", err
		}
		values := []any{u["userId"], u["username"], u["firstName"], u["lastName"], csvDate(u["subscribedAt"]), csvDate(u["firstSubscribedAt"]), yes(u["isSubscribed"])}
		for _, period := range ids {
			code := assigned[allocation{web.Int(u["userId"]), period}]
			values = append(values, yes(code != ""), code)
		}
		out.WriteString("\r\n")
		csvRow(&out, values...)
	}
	if err = users.Err(); err != nil {
		return "", err
	}
	out.WriteString("\r\n\r\n")
	csvRow(&out, "Период", "Всего кодов", "Доступно кодов", "Выдано кодов")
	for _, period := range ids {
		row := counts[period]
		total, used := web.Int(row["total"]), web.Int(row["used"])
		out.WriteString("\r\n")
		csvRow(&out, period, total, total-used, used)
	}
	out.WriteString("\r\n\r\n")
	csvRow(&out, "Период", "Включён", "Сообщение", "Название", "Количество", "Единица времени")
	for _, period := range ids {
		p := web.Map(all[period])
		d := web.Map(p["duration"])
		out.WriteString("\r\n")
		csvRow(&out, period, yes(p["enabled"]), p["message"], p["name"], d["amount"], plural[web.String(d["unit"])][0])
	}
	return out.String(), nil
}
