package metrics

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"time"

	"brandbot/internal/web"
	"github.com/xuri/excelize/v2"
)

const xlsxMime = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

type sheet struct {
	name   string
	widths []float64
	rows   [][]any
}

func workbook(name string, sheets ...sheet) (file, error) {
	book := excelize.NewFile()
	defer book.Close()
	for i, tab := range sheets {
		if i == 0 {
			if err := book.SetSheetName("Sheet1", tab.name); err != nil {
				return file{}, err
			}
		} else if _, err := book.NewSheet(tab.name); err != nil {
			return file{}, err
		}
		for i, w := range tab.widths {
			col, err := excelize.ColumnNumberToName(i + 1)
			if err != nil {
				return file{}, err
			}
			if err := book.SetColWidth(tab.name, col, col, w); err != nil {
				return file{}, err
			}
		}
		for i, row := range tab.rows {
			if err := book.SetSheetRow(tab.name, fmt.Sprintf("A%d", i+1), &row); err != nil {
				return file{}, err
			}
		}
	}
	buf, err := book.WriteToBuffer()
	if err != nil {
		return file{}, err
	}
	return file{name, xlsxMime, buf.Bytes()}, nil
}
func testExcel(_ *http.Request) (any, error) {
	return workbook("test.xlsx", sheet{"Проверка", []float64{15}, [][]any{{"Тестовый столбец"}, {"Тестовые данные"}}})
}
func clock(hours float64) string {
	mins := int64(math.Round(hours * 60))
	return fmt.Sprintf("%02d:%02d", mins/60, mins%60)
}

func (s *service) exportStatistics(r *http.Request) (any, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, badFilter
	}
	d, err := dates(web.String(data["startDate"]), web.String(data["endDate"]))
	if err != nil {
		return nil, err
	}
	bot := r.PathValue("botId")
	if s.queue != nil {
		return s.awaitExport(r.Context(), bot, d)
	}
	return s.statisticsFile(r.Context(), bot, d)
}
func (s *service) statisticsFile(ctx context.Context, bot string, d interval) (file, error) {
	report, err := s.legacyTotals(ctx, bot, d, false, true)
	if err != nil {
		return file{}, err
	}
	name := fmt.Sprintf("statistics_%s_%s.xlsx", bot, time.Now().UTC().Format(time.DateOnly))
	return report.workbook(name)
}

const localDate = "02.01.2006"

func (report breakdown) workbook(name string) (file, error) {
	t := report.total
	summary := sheet{"Общая статистика", []float64{30, 20}, [][]any{
		{"Метрика", "Значение"},
		{"Общее количество пользователей", t.Users},
		{"Активных за период", t.Users},
		{"Общее активное время", clock(t.hours())},
		{"Среднее время на пользователя (минуты)", t.minutes()},
		{"Выдано промокодов", t.PromoCodes},
		{"Завершено квизов", t.Quizzes},
		{"Период", report.period.start.Format(localDate) + " - " + report.period.end.Format(localDate)},
	}}
	sources := sheet{"По источникам", []float64{25, 15, 30, 20, 15, 15}, [][]any{
		{"Источник", "Пользователей", "Активное время", "Среднее время (минуты)", "Промокоды", "Квизы"},
	}}
	for _, src := range report.sources {
		sources.rows = append(sources.rows, []any{src.Source, src.Users, clock(src.Hours), src.Average, src.PromoCodes, src.Quizzes})
	}
	daily := sheet{"Детализация по дням", []float64{15, 25, 18, 30, 15, 15}, [][]any{
		{"Дата", "Источник", "Новые пользователи", "Активное время", "Промокоды", "Квизы"},
	}}
	for _, day := range report.daily {
		date, err := time.Parse(time.DateOnly, day.Date)
		if err != nil {
			return file{}, err
		}
		daily.rows = append(daily.rows, []any{date.Format(localDate), day.Source, day.Users, clock(day.hours()), day.PromoCodes, day.Quizzes})
	}
	top := sheet{"Топ пользователей", []float64{15, 20, 20, 15, 15, 20}, [][]any{
		{"ID пользователя", "Источник", "Активное время (часы)", "Промокоды", "Квизы", "Дата регистрации"},
	}}
	for _, person := range report.top {
		reg := "N/A"
		if d := when(person["firstSourceDate"]); !d.IsZero() {
			reg = d.Format(localDate)
		}
		timeSpent := counters{ActiveTime: web.Int(person["sourceActiveTime"])}
		top.rows = append(top.rows, []any{web.Int(person["userId"]), first(person["firstSource"], "direct"), timeSpent.hours(), web.Int(person["promoCodes"]), web.Int(person["quizzes"]), reg})
	}
	return workbook(name, summary, sources, daily, top)
}
