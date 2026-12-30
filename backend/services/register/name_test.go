package register

import (
	"context"
	"errors"
	"testing"

	"friendship/utils"
	"github.com/go-playground/validator/v10"
)

func TestRegistrationNameValidation(t *testing.T) {
	v := validator.New()
	if err := v.RegisterValidation("username", utils.ValidateNameTag); err != nil {
		t.Fatal(err)
	}
	if err := v.Var("Анна-Мария 2_Ё", "username"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Алиса\n", "Alice\tBob", "Алиса\u200b", "Alice%", "Alice@home", "<Alice>", "Alice'", "     ", " а   "} {
		if v.Var(name, "username") == nil {
			t.Errorf("валидация пропустила %q", name)
		}
		_, err := (&regService{}).CreateUser(context.Background(), CreateUserInput{Name: name})
		if !errors.Is(err, ErrInvalidName) {
			t.Errorf("имя %q, ошибка %v", name, err)
		}
	}
}
