package api

import (
	"encoding/json"
	"strings"
	"testing"
)

// Конфигурация файловой базы в ответе списка (#34): имя, версия и — только
// когда известно — признак незавершённого обновления.
//
// Признак пока не определяется (third_party/1cdinfo/oned/reader.go), поэтому
// «update_incomplete: false» в ответе быть не должно: заказчик прочитал бы это
// как «проверили, обновление завершено».
func TestSourceConfigurationView(t *testing.T) {
	view := configurationView{Name: "БухгалтерияПредприятия", Version: "3.0.145"}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "update_incomplete") {
		t.Fatalf("в ответе ложное «обновление завершено»: %s", raw)
	}

	view.Incomplete = true
	raw, err = json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"update_incomplete":true`) {
		t.Fatalf("признак не дошёл до клиента: %s", raw)
	}
}
