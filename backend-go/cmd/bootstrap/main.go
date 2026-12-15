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
		return errors.New("Запустите команду в интерактивном терминале без аргументов.")
	}
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		uri = "mongodb://127.0.0.1:27019/tg_const_admin_local"
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Path == "" || parsed.Path == "/" {
		return errors.New("Укажите название базы в MONGO_URI.")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		return errors.New("Не удалось подключиться к MongoDB.")
	}
	ctx := context.Background()
	defer client.Disconnect(ctx)
	db := client.Database(strings.TrimPrefix(parsed.Path, "/"))
	err = db.Collection("adminaccounts").FindOne(ctx, struct{}{}).Err()
	if err == nil {
		return errors.New("Первый пользователь уже существует. Добавьте остальных через админпанель.")
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return errors.New("Не удалось проверить учётные записи.")
	}
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Print("Логин суперадминистратора: ")
	if !scanner.Scan() {
		return errors.New("Не удалось прочитать логин.")
	}
	login := scanner.Text()
	fmt.Print("Имя: ")
	if !scanner.Scan() {
		return errors.New("Не удалось прочитать имя.")
	}
	name := scanner.Text()
	fmt.Print("Пароль (12–128 символов, ввод скрыт): ")
	password, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return errors.New("Не удалось прочитать пароль.")
	}
	fmt.Print("Повторите пароль: ")
	again, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil || string(password) != string(again) {
		return errors.New("Пароли не совпадают.")
	}
	if err = adminauth.Bootstrap(ctx, db, login, name, string(password)); err != nil {
		return err
	}
	fmt.Println("Суперадминистратор создан. Можно войти в админпанель.")
	return nil
}
