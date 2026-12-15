package notifier

import (
	"errors"
	"regexp"
)

// Los errores de red de Go suelen incluir la URL completa de la petición.
// Telegram lleva el token en la ruta (/bot<id>:<token>/...), así que cualquier
// error que se registre debe pasar por aquí antes de llegar al log.
var telegramBotTokenPattern = regexp.MustCompile(`bot[0-9]+:[A-Za-z0-9_-]+`)

func redactTelegramError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(telegramBotTokenPattern.ReplaceAllString(err.Error(), "bot<redacted>"))
}
