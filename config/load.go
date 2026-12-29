package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/klinoklaz/dddos/misc"
)

func Cache() *cache {
	return &cfg.Load().Cache
}

func Server() *server {
	return &cfg.Load().Server
}

func Log() *log {
	return &cfg.Load().Log
}

func Rules() *rules {
	return &cfg.Load().Rules
}

func Turnstile() *turnstile {
	return &cfg.Load().Turnstile
}

type LoadFunc func(string) (*everything, error)

func LoadSimple(target string) (*everything, error) {
	tmp := defaults.clone()
	t, err := url.Parse(target)
	if err == nil && t.Host != "" && t.Scheme != "" {
		tmp.Rules.Target.Val = t
		misc.InitSecret(&tmp.Secret)
		cfg.Store(&tmp)
		// return &tmp guarantees causality
		return &tmp, nil
	} else if err != nil {
		return nil, fmt.Errorf("invalid target url: %w", err)
	}
	return nil, fmt.Errorf("incomplete target url: %s", target)
}

var (
	savedFilePath string
	savedComments = make(yaml.CommentMap)
)

func Dump(to io.Writer, JSON bool) error {
	return dump(to, JSON, cfg.Load())
}

func dump(to io.Writer, JSON bool, data *everything) error {
	if JSON {
		je := json.NewEncoder(to)
		je.SetEscapeHTML(false)
		je.SetIndent("", "  ")
		return je.Encode(data)
	} else {
		ye := yaml.NewEncoder(to,
			yaml.Indent(2), yaml.WithComment(savedComments))
		defer ye.Close()
		return ye.Encode(data)
	}
}

// hack: github.com/goccy/go-yaml/internal/errors
type YAMLParserError interface {
	error
	GetMessage() string
	FormatError(bool, bool) string
}

func ReloadFile(_ string) (*everything, error) {
	if savedFilePath == "" {
		return cfg.Load(), errors.New(
			"program is launched without config file, can not reload")
	}
	c, err := LoadFile(savedFilePath)
	// yaml parser errors aren't log friendly
	if yerr, ok := err.(YAMLParserError); ok {
		return c, errors.New("parsing config: " + yerr.GetMessage())
	}
	if errors.Is(err, os.ErrNotExist) {
		// re-generate the file
		var f *os.File
		f, err = os.OpenFile(savedFilePath,
			os.O_CREATE|os.O_RDWR, 0644)
		if err == nil {
			defer f.Close()
			err = Dump(f, strings.HasSuffix(savedFilePath, ".json"))
		}
		if err != nil {
			err = fmt.Errorf("recreating config: %w", err)
		} else {
			err = fmt.Errorf("config file not found, recreated at: %s",
				savedFilePath)
		}
	}
	return c, err
}

// LoadFile returns at first encountered error and if an error
// is returned it didn't update anything. during program launch
// a config error should be treated as fatal
func LoadFile(file string) (*everything, error) {
	savedFilePath, _ = filepath.Abs(file)

	cf, err := os.OpenFile(file, os.O_RDWR, 0)
	var data []byte
	if err == nil {
		defer cf.Close()
		data, err = io.ReadAll(cf)
	}
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	isJSON := strings.HasSuffix(file, ".json")
	var tmp everything
	if isJSON {
		err = json.Unmarshal(data, &tmp)
	} else {
		err = yaml.UnmarshalWithOptions(data, &tmp,
			yaml.CommentToMap(savedComments))
	}
	if yerr, ok := errors.AsType[YAMLParserError](err); ok {
		return nil, yerr
	} else if err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	cpy := tmp.clone()

	for h, t := range tmp.Rules.Targets {
		if !t.valid() {
			return nil, fmt.Errorf(
				"incomplete url in targets: '%s: %s'", h, &t)
		}
	}
	if tmp.Rules.SingleTarget() && !tmp.Rules.Target.valid() {
		return nil, fmt.Errorf(
			"incomplete target url: '%s'", &tmp.Rules.Target)
	}
	tmp.Server.RealIPHeader = textproto.CanonicalMIMEHeaderKey(
		strings.TrimSpace(tmp.Server.RealIPHeader))

	// handle optional fields, use default or old value if absent
	if tmp.Cache.Capacity <= 0 {
		tmp.Cache.Capacity = Cache().Capacity
	}
	// let's trust the user won't set Capacity as < 4 bytes
	if tmp.Cache.MaxBody <= 0 {
		tmp.Cache.MaxBody = tmp.Cache.Capacity / 4 * 3
	}
	if tmp.Server.ListenAddr == "" {
		tmp.Server.ListenAddr = Server().ListenAddr
	}
	if tmp.Log.Level == "" {
		tmp.Log.Level = Log().Level
	}
	if tmp.Log.Location == "" {
		tmp.Log.Location = Log().Location
	}
	if tmp.Rules.StatusFilter == nil {
		tmp.Rules.StatusFilter = Rules().StatusFilter
	}
	if !tmp.Turnstile.SessionTTL.valid() {
		tmp.Turnstile.SessionTTL = Turnstile().SessionTTL
	}

	// check turnstile custom challenge
	if cp := tmp.Turnstile.ChallengePage; cp != "" {
		f, err := os.OpenFile(cp, os.O_RDONLY, 0)
		if err != nil {
			return nil, fmt.Errorf(
				"unusable custom challenge page: %w", err)
		}
		f.Close()
	}

	// not having timeouts doesn't make sense
	if !tmp.Server.IdleTimeout.valid() {
		tmp.Server.IdleTimeout = Server().IdleTimeout
	}
	if !tmp.Server.ReadTimeout.valid() {
		tmp.Server.ReadTimeout = Server().ReadTimeout
	}
	if !tmp.Server.WriteTimeout.valid() {
		tmp.Server.WriteTimeout = Server().WriteTimeout
	}
	if !tmp.Server.FetchTimeout.valid() {
		tmp.Server.FetchTimeout = Server().FetchTimeout
	}

	// set or generate secret used in cookies/tokens
	misc.InitSecret(&tmp.Secret)
	if cpy.Secret != tmp.Secret {
		// cpy retains other info in user config, so
		// if a version update changes default
		// options the user won't be stuck with old values
		cpy.Secret = tmp.Secret
		err = cf.Truncate(0)
		if err == nil {
			_, err = cf.Seek(0, 0)
		}
		if err == nil {
			err = dump(cf, isJSON, &cpy)
		}
		if err != nil {
			return nil, fmt.Errorf(
				"unable to save generated secret: %w", err)
		}
	}

	cfg.Store(&tmp)
	return &tmp, nil
}
