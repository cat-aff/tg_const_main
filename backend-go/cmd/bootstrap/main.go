// Command bootstrap creates the first superadmin interactively on a fresh database.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"brandbot/internal/adminauth"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/term"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) || len(os.Args) != 1 {
		return errors.New("Запустіть команду в інтерактивному терміналі без аргументів.")
	}
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		uri = "mongodb://127.0.0.1:27019/tg_const_admin_local"
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Path == "" || parsed.Path == "/" {
		return errors.New("Вкажіть назву бази в MONGO_URI.")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		return errors.New("Не вдалося підключитися до MongoDB.")
	}
	ctx := context.Background()
	defer client.Disconnect(ctx)
	db := client.Database(strings.TrimPrefix(parsed.Path, "/"))
	err = db.Collection("adminaccounts").FindOne(ctx, struct{}{}).Err()
	if err == nil {
		return errors.New("Перший користувач уже існує. Додайте інших через адмінпанель.")
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return errors.New("Не вдалося перевірити облікові записи.")
	}
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Print("Логін суперадміністратора: ")
	if !scanner.Scan() {
		return errors.New("Не вдалося прочитати логін.")
	}
	login := scanner.Text()
	fmt.Print("Ім’я: ")
	if !scanner.Scan() {
		return errors.New("Не вдалося прочитати ім’я.")
	}
	name := scanner.Text()
	fmt.Print("Пароль (12–128 символів, введення приховане): ")
	password, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return errors.New("Не вдалося прочитати пароль.")
	}
	fmt.Print("Повторіть пароль: ")
	again, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil || string(password) != string(again) {
		return errors.New("Паролі не збігаються.")
	}
	if err = adminauth.Bootstrap(ctx, db, login, name, string(password)); err != nil {
		return err
	}
	fmt.Println("Суперадміністратора створено. Можна увійти в адмінпанель.")
	return nil
}
