// Package adminauth provides the Studio and legacy API authentication boundary.
package adminauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/crypto/scrypt"
)

type account struct {
	ID        bson.ObjectID `bson:"_id" json:"id"`
	Login     string        `bson:"login" json:"login"`
	Name      string        `bson:"name" json:"name"`
	Role      string        `bson:"role" json:"role"`
	Active    bool          `bson:"isActive" json:"isActive"`
	Temporary bool          `bson:"mustChangePassword" json:"mustChangePassword"`
	Created   time.Time     `bson:"createdAt" json:"createdAt"`
	LastLogin *time.Time    `bson:"lastLoginAt,omitempty" json:"lastLoginAt,omitempty"`
	Version   int64         `bson:"sessionVersion" json:"-"`
	Hash      string        `bson:"passwordHash" json:"-"`
	CreatedBy bson.ObjectID `bson:"createdBy,omitempty" json:"-"`
	UpdatedBy bson.ObjectID `bson:"updatedBy,omitempty" json:"-"`
	Updated   time.Time     `bson:"updatedAt" json:"-"`
}

type failure struct {
	status  int
	message string
}

func (e failure) Error() string { return e.message }

var (
	loginPattern   = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9._-]{2,63}|[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,63})$`)
	hashPattern    = regexp.MustCompile(`^scrypt-v1\$([a-f0-9]{32})\$([a-f0-9]{128})$`)
	badLogin       = failure{401, "Невірний логін або пароль."}
	alreadyCreated = failure{409, "Перший обліковий запис уже створено. Скористайтеся входом."}
	// Each scrypt operation uses 32 MiB. Bound peak memory across login and admin work.
	derivations = make(chan struct{}, 2)
)

func randomBytes(n int) []byte {
	buf := make([]byte, n)
	rand.Read(buf)
	return buf
}

func normalize(value string) string {
	login := strings.ToLower(strings.TrimSpace(value))
	if len(login) > 254 || !loginPattern.MatchString(login) {
		return ""
	}
	return login
}

func passwordOK(password string) bool {
	size := len(utf16.Encode([]rune(password)))
	return size >= 12 && size <= 128
}

// adminPasswords.js passes the ASCII hex salt itself as scrypt input.
func derive(password, salt string) ([]byte, error) {
	derivations <- struct{}{}
	defer func() { <-derivations }()
	return scrypt.Key([]byte(password), []byte(salt), 32768, 8, 1, 64)
}

func hashPassword(password string) (string, error) {
	if !passwordOK(password) {
		return "", failure{400, "Пароль має містити від 12 до 128 символів."}
	}
	salt := hex.EncodeToString(randomBytes(16))
	key, err := derive(password, salt)
	if err != nil {
		return "", err
	}
	return "scrypt-v1$" + salt + "$" + hex.EncodeToString(key), nil
}

func verify(password, hash string) bool {
	parts := hashPattern.FindStringSubmatch(hash)
	if len(parts) != 3 || len(utf16.Encode([]rune(password))) > 128 {
		return false
	}
	expected, _ := hex.DecodeString(parts[2])
	key, err := derive(password, parts[1])
	return err == nil && subtle.ConstantTimeCompare(expected, key) == 1
}

func newAccount(login, name, role, password string) (account, error) {
	login = normalize(login)
	name = strings.TrimSpace(name)
	if login == "" {
		return account{}, failure{400, "Вкажіть email або логін із 3–64 латинських літер, цифр, крапок, дефісів чи підкреслень."}
	}
	if name == "" || len(utf16.Encode([]rune(name))) > 100 {
		return account{}, failure{400, "Вкажіть ім’я до 100 символів."}
	}
	if role != "admin" && role != "superadmin" {
		return account{}, failure{400, "Невідома роль."}
	}
	hash, err := hashPassword(password)
	if err != nil {
		return account{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	return account{ID: bson.NewObjectID(), Login: login, Name: name, Role: role, Active: true, Hash: hash, Created: now, Updated: now}, nil
}

func ensureAccounts(ctx context.Context, db *mongo.Database) error {
	_, err := db.Collection("adminaccounts").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "login", Value: 1}}, Options: options.Index().SetUnique(true),
	})
	return err
}

// Bootstrap is a CLI-only operation. A fixed key prevents simultaneous initial accounts.
func Bootstrap(ctx context.Context, db *mongo.Database, login, name, password string) error {
	a, err := newAccount(login, name, "superadmin", password)
	if err != nil {
		return err
	}
	a.ID, _ = bson.ObjectIDFromHex("000000000000000000000001")
	if err := ensureAccounts(ctx, db); err != nil {
		return errors.New("Не вдалося створити індекс адміністраторів.")
	}
	accounts := db.Collection("adminaccounts")
	if err := accounts.FindOne(ctx, bson.M{}).Err(); err == nil {
		return alreadyCreated
	} else if !errors.Is(err, mongo.ErrNoDocuments) {
		return errors.New("Не вдалося перевірити облікові записи.")
	}
	_, err = accounts.InsertOne(ctx, a)
	if mongo.IsDuplicateKeyError(err) {
		return alreadyCreated
	}
	if err != nil {
		return errors.New("Не вдалося створити обліковий запис.")
	}
	return nil
}
