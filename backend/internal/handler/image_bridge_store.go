package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const bridgeDir = "/app/data/image-bridge"
const bridgePolicyPath = bridgeDir + "/policy.json"

type bridgePolicy struct {
	Enabled   bool              `json:"enabled"`
	Chat      bool              `json:"chat"`
	Responses bool              `json:"responses"`
	Stream    bool              `json:"stream"`
	Remote    bool              `json:"remote"`
	Inline    bool              `json:"inline"`
	Multi     bool              `json:"multi"`
	Hours     int               `json:"hours"`
	Pilot     int64             `json:"pilot"`
	Models    map[string]string `json:"models"`
}

var bridgeModelName = regexp.MustCompile(`^[\pL\pN._-]{1,120}$`)
var bridgeFilePattern = regexp.MustCompile(`^([0-9]{10})-[a-f0-9]{40}$`)
var bridgeWrite sync.Mutex

func readBridgePolicy() (p bridgePolicy) {
	data, e := os.ReadFile(bridgePolicyPath)
	if e != nil || json.Unmarshal(data, &p) != nil {
		return bridgePolicy{Hours: 24, Models: map[string]string{}}
	}
	return p
}
func ImageBridgeSettings(c *gin.Context) {
	if c.Request.Method == http.MethodGet {
		response.Success(c, readBridgePolicy())
		return
	}
	var p bridgePolicy
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 65536)
	if c.ShouldBindJSON(&p) != nil || len(p.Models) == 0 || len(p.Models) > 256 || p.Hours < 1 || p.Hours > 24 {
		c.Status(400)
		return
	}
	for k, v := range p.Models {
		if !bridgeModelName.MatchString(k) || (v != "images" && v != "gemini" && v != "images:generate") {
			c.Status(400)
			return
		}
	}
	bridgeWrite.Lock()
	defer bridgeWrite.Unlock()
	p.Pilot = readBridgePolicy().Pilot
	data, _ := json.Marshal(p)
	if os.WriteFile(bridgePolicyPath+".tmp", data, 0600) != nil || os.Rename(bridgePolicyPath+".tmp", bridgePolicyPath) != nil {
		c.Status(500)
		return
	}
	response.Success(c, p)
}
func bridgeRandom(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func bridgeMAC(id string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}
func bridgeFileValid(id, signature string, key []byte, now int64) bool {
	return len(key) == 32 && bridgeExpiry(id) > now && hmac.Equal([]byte(signature), []byte(bridgeMAC(id, key)))
}
func bridgeExpiry(id string) int64 {
	if !bridgeFilePattern.MatchString(id) {
		return 0
	}
	t, _ := strconv.ParseInt(id[:10], 10, 64)
	return t
}
func BridgeDownload(c *gin.Context) {
	id := c.Param("id")
	key, _ := os.ReadFile(bridgeDir + "/signing.key")
	if !bridgeFileValid(id, c.Query("s"), key, time.Now().Unix()) {
		c.Status(404)
		return
	}
	f, e := os.Open(filepath.Join(bridgeDir, id))
	if e != nil {
		c.Status(404)
		return
	}
	defer f.Close()
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
	c.Header("Content-Disposition", "inline")
	http.ServeContent(c.Writer, c.Request, "image", time.Time{}, f)
}

var bridgeGC sync.Once

func bridgeCleanup() {
	for {
		entries, _ := os.ReadDir(bridgeDir)
		now := time.Now().Unix()
		for _, entry := range entries {
			if exp := bridgeExpiry(entry.Name()); exp > 0 && exp <= now && entry.Type().IsRegular() {
				_ = os.Remove(filepath.Join(bridgeDir, entry.Name()))
			}
		}
		time.Sleep(10 * time.Minute)
	}
}
func StartBridgeCleanup() { bridgeGC.Do(func() { go bridgeCleanup() }) }
func bridgeSave(data []byte, hours int) (string, error) {
	id := fmt.Sprintf("%d-%s", time.Now().Add(time.Duration(hours)*time.Hour).Unix(), bridgeRandom(20))
	key, err := os.ReadFile(bridgeDir + "/signing.key")
	if err != nil || len(key) != 32 {
		return "", fmt.Errorf("no signing key")
	}
	base, err := os.ReadFile(bridgeDir + "/origin")
	u, e := url.Parse(strings.TrimSpace(string(base)))
	if err != nil || e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return "", fmt.Errorf("invalid origin")
	}
	bridgeWrite.Lock()
	defer bridgeWrite.Unlock()
	if !bridgeHasSpace(int64(len(data))) {
		return "", fmt.Errorf("image cache full")
	}
	dst := filepath.Join(bridgeDir, id)
	if err = os.WriteFile(dst, data, 0600); err != nil {
		_ = os.Remove(dst)
		return "", err
	}
	return "https://" + u.Host + "/v1/bridge-images/" + id + "?s=" + bridgeMAC(id, key), nil
}

func bridgeHasSpace(reserve int64) bool {
	files, err := os.ReadDir(bridgeDir)
	if err != nil {
		return false
	}
	for _, f := range files {
		if bridgeFilePattern.MatchString(f.Name()) {
			st, e := f.Info()
			if e != nil {
				return false
			}
			reserve += st.Size()
		}
	}
	return reserve <= 4<<30
}
