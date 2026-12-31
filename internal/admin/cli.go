package admin

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/term"
)

func tty() bool { return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) }
func readLine(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line), err
}
func confirm(prompt string) (bool, error) {
	s, err := readLine(prompt)
	return strings.EqualFold(s, "yes") || strings.EqualFold(s, "y"), err
}

func passwordPair(prompt string) (string, error) {
	if !tty() {
		return "", errors.New("Run this command in an interactive terminal or pass --password PASSWORD.")
	}
	read := func(label string) (string, error) {
		fmt.Print(label)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(b), err
	}
	password, err := read(prompt)
	if err != nil {
		return "", err
	}
	again, err := read("Confirm password: ")
	if err != nil {
		return "", err
	}
	if password != again {
		return "", errors.New("Passwords do not match.")
	}
	return password, nil
}

func validateName(name string) error {
	if name == "" {
		return errors.New("Administrator username is required and must not exceed 128 UTF-8 bytes.")
	}
	return nil
}

func newPassword(name, password string) (string, error) {
	length := 0
	letters, other := false, false
	for _, c := range password {
		length += utf16.RuneLen(c)
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			letters = true
		} else {
			other = true
		}
	}
	if length < 5 {
		return "", errors.New("Use a password with at least 5 characters.")
	}
	lower := strings.ToLower(password)
	var warnings []string
	if length < 8 {
		warnings = append(warnings, "is short")
	}
	switch lower {
	case "admin", "admin1", "admin123", "password", "password1", "password123", "qwerty", "qwerty123", "12345", "123456", "12345678", "letmein", "changeme":
		warnings = append(warnings, "is a common password")
	}
	if strings.Trim(password, string([]rune(password)[0])) == "" {
		warnings = append(warnings, "uses one repeated character")
	}
	for _, sequence := range []string{"012345", "12345", "234567", "345678", "456789", "987654", "876543", "765432"} {
		if strings.HasPrefix(password, sequence) {
			warnings = append(warnings, "uses a simple number sequence")
			break
		}
	}
	if strings.Contains(lower, name) {
		warnings = append(warnings, "contains the username")
	}
	if !letters || !other {
		warnings = append(warnings, "uses only one character class")
	}
	if len(warnings) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: this administrator password looks weak because it %s. A longer passphrase is recommended.\n", strings.Join(warnings, ", "))
	}
	return hashPassword(password)
}

func userEvent(tx *sql.Tx, id int64, name, action string, now int64) error {
	_, err := tx.Exec("INSERT INTO admin_user_events(admin_id,username,action,created_at) VALUES(?,?,?,?)", id, name, action, now)
	return err
}

// Setup is the interactive equivalent of tools/create-admin.js.
func Setup(db *sql.DB, sqliteFile string) error {
	if !tty() {
		return errors.New("Run this command in an interactive terminal so the password can be entered without echo.")
	}
	var previous string
	err := db.QueryRow("SELECT username FROM admin_users WHERE id=1").Scan(&previous)
	prompt, action, verb := "Username: ", "created", "Created"
	if err == nil {
		ok, err := confirm(fmt.Sprintf("Primary administrator %q already exists. Replace its credentials? [y/N]: ", previous))
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("Administrator setup cancelled.")
			return nil
		}
		prompt, action, verb = "Username ["+previous+"]: ", "password_changed", "Updated"
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	answer, err := readLine(prompt)
	if err != nil {
		return err
	}
	if answer == "" {
		answer = previous
	}
	name := normalize(answer)
	if err = validateName(name); err != nil {
		return err
	}
	password, err := passwordPair("Password: ")
	if err != nil {
		return err
	}
	hash, err := newPassword(name, password)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	err = transaction(db, func(tx *sql.Tx) error {
		if err := invalidate(tx, 1, now, "administrator_replaced"); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO admin_users(id,username,password_hash,enabled,failed_attempts,challenge_required,created_at,updated_at)
   VALUES(1,?,?,1,0,0,?,?) ON CONFLICT(id) DO UPDATE SET username=excluded.username,password_hash=excluded.password_hash,
   enabled=1,failed_attempts=0,challenge_required=0,last_failure_at=NULL,deleted_at=NULL,updated_at=excluded.updated_at`, name, hash, now, now)
		if err != nil {
			return err
		}
		return userEvent(tx, 1, name, action, now)
	})
	if err == nil {
		fmt.Printf("%s the primary administrator %q. Its existing sessions were invalidated.\nSQLite database: %s\n", verb, name, sqliteFile)
	}
	return err
}

func listUsers(db *sql.DB) error {
	rows, err := db.Query("SELECT username,enabled,created_at,updated_at,deleted_at,last_login_at FROM admin_users ORDER BY username COLLATE NOCASE")
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := func(t sql.NullInt64) string {
		if !t.Valid {
			return "-"
		}
		return time.UnixMilli(t.Int64).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	first := true
	for rows.Next() {
		var name string
		var enabled bool
		var created, updated, deleted, last sql.NullInt64
		if err = rows.Scan(&name, &enabled, &created, &updated, &deleted, &last); err != nil {
			return err
		}
		if first {
			fmt.Println("Username\tStatus\tCreated\tUpdated\tDeleted\tLast login")
			first = false
		}
		status := "disabled"
		if deleted.Valid {
			status = "deleted"
		} else if enabled {
			status = "enabled"
		}
		fmt.Println(strings.Join([]string{name, status, stamp(created), stamp(updated), stamp(deleted), stamp(last)}, "\t"))
	}
	if first {
		fmt.Println("No administrator accounts exist.")
	}
	return rows.Err()
}

type command struct {
	action, name, password string
	prompt                 bool
}

func parseCommand(args []string) (command, error) {
	var c command
	count := 0
	hasPassword := false
	for i := 0; i < len(args); i++ {
		k, v, has := strings.Cut(args[i], "=")
		switch k {
		case "--listusers":
			count++
			c.action = "list"
			continue
		case "--createuser", "--modifyuser", "--deleteuser", "--password":
		default:
			continue
		}
		if !has && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			i++
			v = args[i]
			has = true
		}
		if k == "--password" {
			hasPassword = true
			c.password = v
			c.prompt = !has
			continue
		}
		count++
		c.name = normalize(v)
		switch k {
		case "--createuser":
			c.action = "created"
		case "--deleteuser":
			c.action = "deleted"
		case "--modifyuser":
			c.action = "modify"
			if i+1 < len(args) {
				switch strings.ToLower(args[i+1]) {
				case "enable":
					c.action = "enabled"
				case "disable":
					c.action = "disabled"
				}
			}
		}
	}
	if count != 1 {
		return c, errors.New("Specify exactly one user command.")
	}
	if c.action == "list" {
		return c, nil
	}
	if hasPassword && (c.action == "enabled" || c.action == "disabled") {
		return c, errors.New("Specify only one of --password, enable, or disable.")
	}
	if c.action == "modify" {
		if !hasPassword {
			return c, errors.New("--modifyuser requires --password [PASSWORD], enable, or disable.")
		}
		c.action = "password_changed"
	}
	if c.action == "created" && !hasPassword {
		c.prompt = true
	}
	return c, validateName(c.name)
}

func Manage(db *sql.DB, args []string) error {
	c, err := parseCommand(args)
	if err != nil {
		return err
	}
	if c.action == "list" {
		return listUsers(db)
	}
	if c.action == "deleted" {
		if !tty() {
			return errors.New("Administrator deletion requires an interactive terminal confirmation.")
		}
		ok, err := confirm(fmt.Sprintf("Delete administrator %q? This account will no longer be able to sign in. [y/N]: ", c.name))
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("Administrator deletion cancelled.")
			return nil
		}
	}
	var hash string
	if c.action == "created" || c.action == "password_changed" {
		if c.prompt {
			label := "Password: "
			if c.action == "password_changed" {
				label = "New password: "
			}
			c.password, err = passwordPair(label)
			if err != nil {
				return err
			}
		}
		hash, err = newPassword(c.name, c.password)
		if err != nil {
			return err
		}
	}
	if err = updateUser(db, c.action, c.name, hash); err != nil {
		return err
	}
	verb := map[string]string{"created": "Created", "enabled": "Enabled", "disabled": "Disabled", "deleted": "Deleted", "password_changed": "Updated password for"}[c.action]
	suffix := ""
	if c.action != "created" && c.action != "enabled" {
		suffix = " Active sessions were closed."
	}
	fmt.Printf("%s administrator %q.%s\n", verb, c.name, suffix)
	return nil
}

func updateUser(db *sql.DB, action, name, hash string) error {
	now := time.Now().UnixMilli()
	return transaction(db, func(tx *sql.Tx) error {
		var id int64
		var deleted sql.NullInt64
		err := tx.QueryRow("SELECT id,deleted_at FROM admin_users WHERE username=? COLLATE NOCASE", name).Scan(&id, &deleted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if action == "created" {
			if err == nil && !deleted.Valid {
				return fmt.Errorf("Administrator %q already exists.", name)
			}
			err = tx.QueryRow(`INSERT INTO admin_users(username,password_hash,enabled,failed_attempts,challenge_required,created_at,updated_at)
     VALUES(?,?,1,0,0,?,?) ON CONFLICT(username) DO UPDATE SET password_hash=excluded.password_hash,enabled=1,failed_attempts=0,
     challenge_required=0,last_failure_at=NULL,last_login_at=NULL,created_at=excluded.created_at,updated_at=excluded.updated_at,
     deleted_at=NULL RETURNING id`, name, hash, now, now).Scan(&id)
		} else {
			if err != nil || deleted.Valid {
				return fmt.Errorf("Administrator %q does not exist.", name)
			}
			if action == "password_changed" {
				_, err = tx.Exec("UPDATE admin_users SET password_hash=?,failed_attempts=0,challenge_required=0,last_failure_at=NULL,updated_at=? WHERE id=?", hash, now, id)
			} else {
				var removed any
				if action == "deleted" {
					removed = now
				}
				_, err = tx.Exec("UPDATE admin_users SET enabled=?,failed_attempts=0,challenge_required=0,last_failure_at=NULL,updated_at=?,deleted_at=? WHERE id=?", action == "enabled", now, removed, id)
			}
			if err == nil && action != "enabled" {
				reason := "administrator_" + action
				if action == "password_changed" {
					reason = action
				}
				err = invalidate(tx, id, now, reason)
			}
		}
		if err != nil {
			return err
		}
		return userEvent(tx, id, name, action, now)
	})
}
