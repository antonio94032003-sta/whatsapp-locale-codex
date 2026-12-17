package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const address = "127.0.0.1:48761"

type credentials struct {
	APIKey   string
	JWTKey   string
	Password string
}

func secret() (string, error) {
	var value [32]byte
	_, err := rand.Read(value[:])
	return hex.EncodeToString(value[:]), err
}

func loadCredentials(path string, create bool) (credentials, error) {
	var config credentials
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		for _, field := range []*string{&config.APIKey, &config.JWTKey, &config.Password} {
			*field, err = secret()
			if err != nil {
				return credentials{}, err
			}
		}
		data, err = json.Marshal(config)
		if err != nil {
			return credentials{}, err
		}
		temp, err := os.CreateTemp(filepath.Dir(path), "credentials-*.tmp")
		if err != nil {
			return credentials{}, err
		}
		defer os.Remove(temp.Name())
		_, writeErr := temp.Write(data)
		if err := errors.Join(writeErr, temp.Close()); err != nil {
			return credentials{}, err
		}
		if err := os.Rename(temp.Name(), path); err != nil {
			return credentials{}, err
		}
	}
	if err != nil {
		return credentials{}, fmt.Errorf("avvia prima Avvia WhatsApp.cmd: %w", err)
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return credentials{}, err
	}
	if len(config.APIKey) != 64 || len(config.JWTKey) != 64 || len(config.Password) != 64 {
		return credentials{}, errors.New("credenziali locali incomplete")
	}
	return config, nil
}

func run() error {
	if len(os.Args) != 2 || (os.Args[1] != "bridge" && os.Args[1] != "mcp") {
		return errors.New("uso: whatsapp-locale.exe bridge|mcp")
	}
	bridge := os.Args[1] == "bridge"
	state := os.Getenv("WHATSAPP_LOCAL_DATA")
	if state == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		state = filepath.Join(base, "WhatsAppLocaleCodex")
	}
	if bridge {
		if err := os.MkdirAll(state, 0700); err != nil {
			return err
		}
		listener, err := net.Listen("tcp4", address)
		if err != nil {
			return fmt.Errorf("la porta %s e' gia' occupata: %w", address, err)
		}
		listener.Close()
	}
	config, err := loadCredentials(filepath.Join(state, "credentials.json"), bridge)
	if err != nil {
		return err
	}

	executable, err := os.Executable()
	if err != nil {
		return err
	}
	binary := "whatsapp-mcp.exe"
	env := map[string]string{
		"WHATSAPP_API_KEY": config.APIKey,
		"API_BASE_URL":     "http://" + address + "/api",
		"IS_HTTP":          "false",
		"READ_ONLY":        "false",
	}
	if bridge {
		binary = "whatsapp-bridge.exe"
		env["WHATSAPP_JWT_SECRET"] = config.JWTKey
		env["DASHBOARD_PASSWORD"] = config.Password
		env["DASHBOARD_PRIVACY"] = "reveal"
		env["HOST"], env["PORT"], _ = strings.Cut(address, ":")
		env["IS_POSTGRES"] = "false"
		env["WEBHOOK_URL"] = ""
		env["LOG_LEVEL"] = "WARN"
		fmt.Printf("Pannello locale: http://%s/dashboard/\nPassword locale: %s\n\n", address, config.Password)
	}
	child := exec.Command(filepath.Join(filepath.Dir(executable), binary))
	child.Dir = state
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.Env = os.Environ()
	for key, value := range env {
		child.Env = append(child.Env, key+"="+value)
	}
	return child.Run()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
