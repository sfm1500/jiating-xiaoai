package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"time"
)

const pluginDigest = "5f07d4d2712c71468242eb831b0d3aa5da878a492c1934c12fb04eb258b28928"
const configPath = "/jsplugin/miot/config"

type songloft struct {
	base, username, password string
	client                   *http.Client
}

func newSongloft(base, user, password string) *songloft {
	return &songloft{base + "/api/v1", user, password, isolatedClient(30 * time.Second)}
}

func (p *songloft) call(ctx context.Context, path, token string, payload, result any) error {
	method := "GET"
	var buf bytes.Buffer
	kind := "application/json"
	if payload != nil {
		method = "POST"
		if data, ok := payload.([]byte); ok {
			form := multipart.NewWriter(&buf)
			file, err := form.CreateFormFile("file", "miot.jsplugin.zip")
			if err != nil {
				return err
			}
			if _, err = file.Write(data); err != nil {
				return err
			}
			if err = form.Close(); err != nil {
				return err
			}
			kind = form.FormDataContentType()
		} else if err := json.NewEncoder(&buf).Encode(payload); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, &buf)
	if err != nil {
		return errors.New("invalid Songloft address")
	}
	req.Header.Set("Content-Type", kind)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("Songloft %s unavailable", path)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("Songloft %s HTTP %d", path, resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(result) != nil {
		return fmt.Errorf("invalid Songloft %s response", path)
	}
	return nil
}

func (p *songloft) install(ctx context.Context, token string) error {
	var list struct {
		Plugins []struct {
			EntryPath string `json:"entry_path"`
		}
	}
	if err := p.call(ctx, "/jsplugins/", token, nil, &list); err != nil {
		return err
	}
	for _, plugin := range list.Plugins {
		if plugin.EntryPath == "miot" {
			return nil
		}
	}
	data, err := os.ReadFile("miot.jsplugin.zip")
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != pluginDigest {
		return errors.New("missing or invalid MIoT package")
	}
	var result struct{ Success int }
	if err := p.call(ctx, "/jsplugins/upload", token, data, &result); err != nil {
		return err
	}
	if result.Success != 1 {
		return errors.New("MIoT installation failed")
	}
	return nil
}

func (b *bridge) configure(ctx context.Context, internal string) error {
	p := b.player
	var login struct {
		Token string `json:"access_token"`
	}
	credentials := map[string]string{"username": p.username, "password": p.password}
	if err := p.call(ctx, "/auth/login", "", credentials, &login); err != nil {
		return err
	}
	if login.Token == "" {
		return errors.New("Songloft login failed")
	}
	if err := p.install(ctx, login.Token); err != nil {
		return err
	}
	source := map[string]any{"id": "jiating", "name": "家听", "url": internal + searchPath, "token": "Bearer " + b.key, "enabled": true}
	config := map[string]any{
		"server_host": b.public, "timezone": "Asia/Shanghai",
		"conversation_monitor_enabled": true, "voice_command_enabled": true,
		"external_search_enabled": true, "external_search_sources": []any{source},
		"external_search_no_import": true, "external_search_timeout": 35, "search_priority": "external_first",
	}
	var result struct{ Success bool }
	if err := p.call(ctx, configPath, login.Token, config, &result); err != nil {
		return err
	}
	if !result.Success {
		return errors.New("MIoT rejected settings")
	}
	return nil
}
