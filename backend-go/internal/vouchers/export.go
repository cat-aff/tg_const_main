package vouchers

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/xuri/excelize/v2"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s service) export(w http.ResponseWriter, r *http.Request) {
	p, err := s.pool(r)
	if err != nil {
		respondError(w, err)
		return
	}
	file := excelize.NewFile()
	defer file.Close()
	if err = p.spreadsheet(r.Context(), file); err != nil {
		respondError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="brandbot-vouchers.xlsx"`)
	if err = file.Write(w); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (p pool) spreadsheet(ctx context.Context, file *excelize.File) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cursor, err := p.collection.Find(ctx, p.filter, options.Find().SetSort(doc{"_id": 1}).SetProjection(codeFields))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	if err = file.SetSheetName("Sheet1", "Ваучеры"); err != nil {
		return err
	}
	stream, err := file.NewStreamWriter("Ваучеры")
	if err != nil {
		return err
	}
	header := []any{"Код", "Выдан", "ID Telegram"}
	if p.interactive {
		header = append(header, "Выдавался ранее")
	}
	header = append(header, "Действует до (UTC)", "Время выдачи (UTC)")
	if err = stream.SetRow("A1", header); err != nil {
		return err
	}
	for line := 2; cursor.Next(ctx); line++ {
		var row doc
		if err = cursor.Decode(&row); err != nil {
			return err
		}
		values := []any{row["code"], row["activated"] == true, owner(row)}
		if p.interactive {
			values = append(values, protected(row))
		}
		for _, k := range []string{"expiresAt", "activatedAt"} {
			when := ""
			if stamp := date(row[k]); !stamp.IsZero() {
				when = stamp.UTC().Format(time.RFC3339)
			}
			values = append(values, when)
		}
		if err = stream.SetRow("A"+strconv.Itoa(line), values); err != nil {
			return err
		}
	}
	if err = cursor.Err(); err != nil {
		return err
	}
	return stream.Flush()
}
