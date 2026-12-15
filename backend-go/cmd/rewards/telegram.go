package main

import (
	"context"
	"net/http"

	"brandbot/internal/keyboard"
	"brandbot/internal/telegram"
)

type renderRequest struct {
	telegram.FormatRequest
	Navigation *keyboard.Request `json:"navigation"`
}

type renderResult struct {
	telegram.FormatResult
	Navigation *keyboard.Result `json:"navigation,omitempty"`
}

func render(_ context.Context, input renderRequest) (renderResult, error) {
	result := renderResult{FormatResult: telegram.Format(input.FormatRequest)}
	if input.Navigation != nil {
		navigation, err := keyboard.Build(*input.Navigation)
		if err != nil {
			return renderResult{}, err
		}
		result.Navigation = &navigation
	}
	return result, nil
}

// The sender supplies only verified filenames. No paths or Telegram credentials
// cross this boundary and no operation is executed by these handlers.
func registerTelegram(mux *http.ServeMux) {
	post(mux, "/telegram/render", 2<<20, render)
	post(mux, "/telegram/plan", 2<<20, func(_ context.Context, input telegram.PlanRequest) (telegram.PlanResult, error) {
		return telegram.Plan(input), nil
	})
}
