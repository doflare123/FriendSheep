package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"friendship/services/users"
	"friendship/utils"
	"github.com/gin-gonic/gin"
)

type UserSearcher interface {
	Search(context.Context, uint, string, int, int) (users.SearchResult, error)
}

type UserSearchHandler struct{ service UserSearcher }

func NewUserSearchHandler(service UserSearcher) *UserSearchHandler {
	return &UserSearchHandler{service: service}
}

// Search ищет пользователей и отмечает закрытые профили.
// @Summary Поиск пользователей по имени или @us
// @Description Начальный @ переключает поиск на us. Регистр не учитывается. Сначала точное совпадение, затем префикс, затем подстрока по позиции, длине поля и ID. Сам пользователь исключён. Каждый результат содержит isPrivate. Только у закрытых профилей он равен true. При открытии чужого закрытого профиля сервер вернёт 403 profile_closed.
// @Description Посторонние символы игнорируются, пустой результат очистки даёт 400. Для имени разрешены буквы, цифры, пробел, дефис и подчёркивание, для us — латинские буквы ASCII, цифры ASCII и подчёркивание.
// @Tags Users
// @Produce json
// @Security BearerAuth
// @Param q query string true "До 512 байт до очистки, до 100 символов имени или 32 символов us после очистки"
// @Param page query int false "Номер страницы" default(1) minimum(1) maximum(10000)
// @Param limit query int false "Размер страницы" default(20) minimum(1) maximum(100)
// @Success 200 {object} users.SearchResult
// @Failure 400 {object} dto.ErrorResponse
// @Failure 401 {object} dto.ErrorResponse
// @Failure 429 {object} dto.ErrorResponse
// @Failure 500 {object} dto.ErrorResponse
// @Router /api/v2/users/search [get]
func (h *UserSearchHandler) Search(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	viewer, ok := profileUserID(c)
	if !ok {
		return
	}
	params, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(params["q"]) != 1 {
		invalidSearch(c)
		return
	}
	page, limit := 1, 20
	for key, target := range map[string]*int{"page": &page, "limit": &limit} {
		if values, exists := params[key]; exists {
			n, err := strconv.Atoi(values[0])
			if len(values) != 1 || err != nil {
				invalidSearch(c)
				return
			}
			*target = n
		}
	}
	result, err := h.service.Search(c.Request.Context(), viewer, params.Get("q"), page, limit)
	switch {
	case errors.Is(err, users.ErrInvalidSearch):
		invalidSearch(c)
	case err != nil:
		handleUserProfileError(c, err)
	default:
		c.JSON(http.StatusOK, result)
	}
}

func invalidSearch(c *gin.Context) {
	utils.BadRequest(c, "invalid_user_search", utils.WithMessage("Проверьте строку поиска, номер и размер страницы"))
}
