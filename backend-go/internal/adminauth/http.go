package adminauth

import (
	"errors"
	"net/http"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type body map[string]any

func (b body) text(field string) string { s, _ := b[field].(string); return s }

type endpoint func(http.ResponseWriter, *http.Request, body) error

func (s *Service) Register(mux *http.ServeMux) {
	route := func(path string, super bool, handler endpoint) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if super && !IsSuperadmin(r) {
				web.Error(w, 403, "Только суперадминистратор может управлять доступом.")
				return
			}
			var data body
			if r.Method != "GET" && r.Method != "HEAD" && r.ContentLength != 0 {
				if err := web.Decode(r, &data, 4096); err != nil {
					var tooLarge *http.MaxBytesError
					if errors.As(err, &tooLarge) {
						web.Error(w, 413, "Слишком большой запрос.")
					} else {
						web.Error(w, 400, "Требуется JSON-объект с изменениями доступа.")
					}
					return
				}
			}
			if err := handler(w, r, data); err != nil {
				authError(w, err)
			}
		})
	}
	route("POST /api/auth/login", false, s.login)
	route("GET /api/auth/me", false, func(w http.ResponseWriter, r *http.Request, _ body) error {
		actor := current(r)
		web.JSON(w, 200, bson.M{"user": actor.Account, "csrfToken": actor.Token})
		return nil
	})
	route("POST /api/auth/logout", false, func(w http.ResponseWriter, r *http.Request, _ body) error {
		if err := s.destroy(r); err != nil {
			return err
		}
		s.setCookie(w, "", time.Unix(0, 0))
		web.JSON(w, 200, bson.M{"success": true})
		return nil
	})
	route("POST /api/auth/password", false, s.changePassword)
	route("GET /api/admin-users", true, s.list)
	route("POST /api/admin-users", true, s.create)
	route("PATCH /api/admin-users/{id}", true, s.patch)
	route("POST /api/admin-users/{id}/reset-password", true, s.reset)
}

func (s *Service) login(w http.ResponseWriter, r *http.Request, data body) error {
	if !s.limiter.allow(w, r) {
		return failure{429, "Слишком много попыток входа. Повторите через 15 минут."}
	}
	var a account
	accounts := s.db.Collection("adminaccounts")
	login := normalize(data.text("login"))
	if login != "" {
		err := accounts.FindOne(r.Context(), bson.M{"login": login}).Decode(&a)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return err
		}
	}
	hash := a.Hash
	if hash == "" {
		hash = s.dummy
	}
	if !verify(data.text("password"), hash) || !a.Active || a.Hash == "" {
		return badLogin
	}
	now := time.Now()
	filter := bson.M{"_id": a.ID, "sessionVersion": a.Version, "isActive": true}
	err := accounts.FindOneAndUpdate(r.Context(), filter, bson.M{"$set": bson.M{"lastLoginAt": now, "updatedAt": now}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return badLogin
	}
	if err != nil {
		return err
	}
	return s.signIn(w, r, a)
}

func (s *Service) changePassword(w http.ResponseWriter, r *http.Request, data body) error {
	next, prev := data.text("newPassword"), data.text("currentPassword")
	if !passwordOK(next) {
		return failure{400, "Пароль должен содержать от 12 до 128 символов."}
	}
	if prev == next {
		return failure{400, "Новый пароль должен отличаться от текущего."}
	}
	a := current(r).Account
	accounts := s.db.Collection("adminaccounts")
	filter := bson.M{"_id": a.ID, "sessionVersion": a.Version, "isActive": true}
	revoked := failure{401, "Сеанс завершён. Войдите снова."}
	err := accounts.FindOne(r.Context(), filter).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return revoked
	}
	if err != nil {
		return err
	}
	if !verify(prev, a.Hash) {
		return failure{400, "Неверный текущий пароль."}
	}
	hash, err := hashPassword(next)
	if err != nil {
		return err
	}
	update := bson.M{"$set": bson.M{"passwordHash": hash, "mustChangePassword": false, "updatedAt": time.Now()}, "$inc": bson.M{"sessionVersion": 1}}
	err = accounts.FindOneAndUpdate(r.Context(), filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return revoked
	}
	if err != nil {
		return err
	}
	return s.signIn(w, r, a)
}

func (s *Service) list(w http.ResponseWriter, r *http.Request, _ body) error {
	ctx := r.Context()
	cursor, err := s.db.Collection("adminaccounts").Find(ctx, bson.M{}, options.Find().SetSort(bson.M{"createdAt": 1}).SetProjection(bson.M{"passwordHash": 0, "sessionVersion": 0}))
	if err != nil {
		return err
	}
	users := []account{}
	if err = cursor.All(ctx, &users); err != nil {
		return err
	}
	web.JSON(w, 200, bson.M{"users": users})
	return nil
}

// Reload permissions inside the same critical section as revocation. A second
// superadmin cannot revoke the first after the first disabled their session.
func (s *Service) mutate(r *http.Request, fn func(bson.ObjectID, *mongo.Collection) error) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	p, err := s.authenticate(r)
	if err != nil {
		return err
	}
	if p.Account.Role != "superadmin" || p.Account.Temporary {
		return failure{403, "Право управлять доступом отозвано."}
	}
	return fn(p.Account.ID, s.db.Collection("adminaccounts"))
}

func (s *Service) create(w http.ResponseWriter, r *http.Request, data body) error {
	role := data.text("role")
	if data["role"] == nil || data["role"] == "" {
		role = "admin"
	}
	a, err := newAccount(data.text("login"), data.text("name"), role, data.text("password"))
	if err != nil {
		return err
	}
	err = s.mutate(r, func(id bson.ObjectID, c *mongo.Collection) error {
		a.Temporary = true
		a.CreatedBy = id
		a.UpdatedBy = id
		_, err := c.InsertOne(r.Context(), a)
		return err
	})
	if err == nil {
		web.JSON(w, 201, bson.M{"user": a})
	}
	return err
}

var invalidID = failure{400, "Неверный ID пользователя."}

func (s *Service) reset(w http.ResponseWriter, r *http.Request, data body) error {
	id, err := bson.ObjectIDFromHex(r.PathValue("id"))
	if err != nil {
		return invalidID
	}
	hash, err := hashPassword(data.text("password"))
	if err != nil {
		return err
	}
	return s.update(w, r, id, bson.M{"passwordHash": hash, "mustChangePassword": true})
}

func (s *Service) patch(w http.ResponseWriter, r *http.Request, data body) error {
	id, err := bson.ObjectIDFromHex(r.PathValue("id"))
	if err != nil {
		return invalidID
	}
	changes := bson.M{}
	if role, ok := data["role"]; ok {
		if role != "admin" && role != "superadmin" {
			return failure{400, "Неизвестная роль."}
		}
		changes["role"] = role
	}
	if active, ok := data["isActive"]; ok {
		if _, valid := active.(bool); !valid {
			return failure{400, "Неверный статус доступа."}
		}
		changes["isActive"] = active
	}
	if len(changes) == 0 {
		return failure{400, "Нет изменений доступа."}
	}
	return s.update(w, r, id, changes)
}

func (s *Service) update(w http.ResponseWriter, r *http.Request, id bson.ObjectID, changes bson.M) error {
	var a account
	err := s.mutate(r, func(actor bson.ObjectID, c *mongo.Collection) error {
		if actor == id {
			if changes["passwordHash"] != nil {
				return failure{409, "Измените свой пароль через меню профиля."}
			}
			if changes["role"] == "admin" || changes["isActive"] == false {
				return failure{409, "Нельзя отозвать собственный доступ или понизить свою роль."}
			}
		}
		// The actor is an active superadmin and cannot revoke themself.
		changes["updatedBy"] = actor
		changes["updatedAt"] = time.Now()
		return c.FindOneAndUpdate(r.Context(), bson.M{"_id": id}, bson.M{"$set": changes, "$inc": bson.M{"sessionVersion": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&a)
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return failure{404, "Пользователь не найден."}
	}
	if err == nil {
		web.JSON(w, 200, bson.M{"user": a})
	}
	return err
}
