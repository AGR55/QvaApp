package notifier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTelegramErrorsRedactBotToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	baseURL := server.URL
	server.Close()

	client := NewClient("123456:SECRET-token_abc", baseURL)
	if _, err := client.GetUpdates(context.Background(), 0, time.Second); err == nil {
		t.Fatal("se esperaba error de conexión en GetUpdates")
	} else if strings.Contains(err.Error(), "SECRET-token_abc") || !strings.Contains(err.Error(), "bot<redacted>") {
		t.Fatalf("GetUpdates expuso el token: %v", err)
	}
	if err := client.SendMessage(context.Background(), "1", "hola"); err == nil {
		t.Fatal("se esperaba error de conexión en SendMessage")
	} else if strings.Contains(err.Error(), "SECRET-token_abc") || !strings.Contains(err.Error(), "bot<redacted>") {
		t.Fatalf("SendMessage expuso el token: %v", err)
	}
	if err := client.AnswerCallbackQuery(context.Background(), "callback-1"); err == nil {
		t.Fatal("se esperaba error de conexión en AnswerCallbackQuery")
	} else if strings.Contains(err.Error(), "SECRET-token_abc") || !strings.Contains(err.Error(), "bot<redacted>") {
		t.Fatalf("AnswerCallbackQuery expuso el token: %v", err)
	}
}

func TestRedactTelegramErrorText(t *testing.T) {
	raw := `Get "https://api.telegram.org/bot8948732159:AAExampleToken/getUpdates?offset=1": context deadline exceeded`
	redacted := redactTelegramError(errorString(raw)).Error()
	if strings.Contains(redacted, "AAExampleToken") || !strings.Contains(redacted, "bot<redacted>") {
		t.Fatalf("error no redactado: %s", redacted)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }
