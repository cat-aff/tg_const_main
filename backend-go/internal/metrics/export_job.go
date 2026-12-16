package metrics

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The workbook can exceed MongoDB's document limit. Use the shared volume,
// never a public upload URL, for the short-lived result.
func (s *service) buildExport(ctx context.Context, m doc) (doc, error) {
	start, ok := m["start"].(bson.DateTime)
	end, valid := m["end"].(bson.DateTime)
	if !ok || !valid {
		return nil, os.ErrInvalid
	}
	report, err := s.statisticsFile(ctx, web.String(m["bot"]), interval{start.Time().UTC(), end.Time().UTC()})
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(s.uploads, ".stats-*.xlsx")
	if err != nil {
		return nil, err
	}
	_, err = f.Write(report.data)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		os.Remove(f.Name())
		return nil, os.ErrInvalid
	}
	return doc{"file": filepath.Base(f.Name()), "name": report.name}, nil
}
func (s *service) awaitExport(ctx context.Context, bot string, d interval) (file, error) {
	result, err := s.queue.Do(ctx, "excel", doc{"bot": bot, "start": d.start, "end": d.end})
	if err != nil {
		return file{}, err
	}
	name := web.String(result["file"])
	if filepath.Base(name) != name || !strings.HasPrefix(name, ".stats-") {
		return file{}, os.ErrInvalid
	}
	path := filepath.Join(s.uploads, name)
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	return file{web.String(result["name"]), xlsxMime, data}, err
}
