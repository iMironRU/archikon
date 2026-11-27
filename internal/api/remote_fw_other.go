//go:build !windows

package api

import "fmt"

// applyFirewall — вне Windows правило не пишем: там панель обычно за обратным
// прокси, и «открыть порт» делается его настройкой, а не нашим кодом.
func applyFirewall(RemoteAccess) error { return nil }

// rebindListen — вне Windows служба работает под менеджером (systemd, launchd):
// адрес меняется там, и мы не трогаем чужие механизмы.
func rebindListen(string, string) error {
	return fmt.Errorf("смена адреса прослушивания — только для службы Windows")
}
