// Package yun139 provides an interface to the China Mobile Cloud (139 Yun)
// personal cloud storage system.
//
// The package is called yun139 rather than 139 because a Go package name has
// to be a valid identifier.
package yun139

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/139/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/lib/rest"
)

const (
	minSleep      = 10 * time.Millisecond
	maxSleep      = 2 * time.Second
	decayConstant = 1 // bigger for slower decay, exponential

	// The personal cloud is served from a host which depends on the account,
	// so it has to be looked up before it can be used.
	routePolicyURL = "https://user-njs.yun.139.com/user/route/qryRoutePolicy"
	// rootFolderID is the ID of the root folder of the personal cloud
	rootFolderID = "/"

	// listPageSize is the number of items requested in each listing call
	listPageSize = 100
	// maxPartsPerRequest is the largest number of part upload URLs the API
	// hands out at once
	maxPartsPerRequest = 100

	defaultPartSize = fs.SizeSuffix(100 * 1024 * 1024)
	largePartSize   = fs.SizeSuffix(512 * 1024 * 1024)
	// largeFileCutoff is the size above which the larger part size is used to
	// keep the number of parts within the limit the API allows
	largeFileCutoff = fs.SizeSuffix(30 * 1024 * 1024 * 1024)

	// signTimeFormat is the timestamp format used in the request signature
	signTimeFormat = "2006-01-02 15:04:05"

	// refreshWindow is how long before expiry the authorization token is
	// refreshed. The token lasts 30 days and is only renewed once it has less
	// than this much left, which is what the official client does.
	refreshWindow = 15 * 24 * time.Hour

	// Endpoints used to turn the configured credentials into an authorization
	// token
	tokenRefreshURL  = "https://aas.caiyun.feixin.10086.cn:443/tellin/authTokenRefresh.do"
	passwordLoginURL = "https://mail.10086.cn/Login/Login.ashx"
	artifactURL      = "https://smsrebuild1.mail.10086.cn/setting/s"
	thirdLoginURL    = "https://user-njs.yun.139.com/user/thirdlogin"

	// AES keys used while swapping a mail session for an authorization token
	keyHex1 = "73634235495062495331515373756c734e7253306c673d3d"
	keyHex2 = "7150714477323633586746674c337538"
)

// retryErrorCodes is a slice of error codes that we will retry
var retryErrorCodes = []int{
	429, // Too Many Requests.
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
	509, // Bandwidth Limit Exceeded
}

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "139",
		Description: "China Mobile Cloud (139 Yun)",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name: "authorization",
			Help: `Authorization token.

This is the value the web client sends in the Authorization header, base64
encoded, and can be copied out of the browser (see the docs). Do not add a
"Basic " prefix to it.

If it is left blank rclone will log in using the mail_cookies, username and
password options instead.`,
			Sensitive: true,
		}, {
			Name: "root_folder_id",
			Help: `ID of the root folder.

Leave this blank normally, rclone will use the root of the personal cloud.

If you want rclone to be restricted to a particular folder you can fill in
the ID of that folder here.`,
			Default:   rootFolderID,
			Advanced:  true,
			Sensitive: true,
		}, {
			Name: "mail_cookies",
			Help: `Cookies from mail.10086.cn.

Can be used on its own for a cookie login, provided it contains Os_SSo_Sid and
RMKEY, or together with username and password for a full login fallback.`,
			Sensitive: true,
			Advanced:  true,
		}, {
			Name:     "username",
			Help:     "Account phone number, only needed for the password login fallback.\n\nRequires mail_cookies and password to be set too.",
			Advanced: true,
		}, {
			Name:      "password",
			Help:      "Account password, only needed for the password login fallback.\n\nRequires mail_cookies and username to be set too.",
			Sensitive: true,
			Advanced:  true,
		}, {
			Name:     "upload_part_size",
			Help:     "Part size for multi part uploads.\n\nLeave as 0 to let rclone choose a size based on the size of the file.",
			Default:  fs.SizeSuffix(0),
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: (encoder.EncodeZero |
				encoder.EncodeSlash |
				encoder.EncodeCtl |
				encoder.EncodeDel |
				encoder.EncodeDot),
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Authorization string               `config:"authorization"`
	RootFolderID  string               `config:"root_folder_id"`
	MailCookies   string               `config:"mail_cookies"`
	Username      string               `config:"username"`
	Password      string               `config:"password"`
	PartSize      fs.SizeSuffix        `config:"upload_part_size"`
	Enc           encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote 139 personal cloud
type Fs struct {
	name      string
	root      string
	opt       Options
	features  *fs.Features
	srv       *rest.Client // connection to the personal cloud API
	authSrv   *rest.Client // connection to the login and routing APIs
	fileSrv   *rest.Client // connection used for upload and download URLs
	pacer     *fs.Pacer
	dirCache  *dircache.DirCache
	m         configmap.Mapper
	authMu    sync.Mutex
	auth      string    // the current value of the Authorization header
	account   string    // account extracted from auth
	expiry    time.Time // when auth expires
	cloudHost string    // host serving the personal cloud API for this account
}

// Object describes a 139 file
type Object struct {
	fs      *Fs
	remote  string
	id      string
	size    int64
	modTime time.Time
	hash    string // the SHA256 the server holds for this file, "" if unknown
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("139 root '%s'", f.root)
}

// Precision returns the precision of the modification times of this Fs
//
// The API has no way of setting the modification time of an object, so
// reporting a precision of ModTimeNotSupported makes rclone compare objects
// by size rather than by modification time.
func (f *Fs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

// Hashes returns the supported hash sets
//
// Listings include the SHA256 of every file the server has hashed, which is
// every file rclone uploads, so SHA256 is supported. Files whose checksum the
// server doesn't know report no hash and are compared by size.
func (f *Fs) Hashes() hash.Set {
	return hash.NewHashSet(hash.SHA256)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// withRoot returns a shallow copy of f pointing at a different root. It is
// written out long hand so that the lock in Fs is not copied.
func (f *Fs) withRoot(root string) *Fs {
	return &Fs{
		name:      f.name,
		root:      root,
		opt:       f.opt,
		features:  f.features,
		srv:       f.srv,
		authSrv:   f.authSrv,
		fileSrv:   f.fileSrv,
		pacer:     f.pacer,
		m:         f.m,
		auth:      f.auth,
		account:   f.account,
		expiry:    f.expiry,
		cloudHost: f.cloudHost,
	}
}

// NewFs constructs an Fs from the path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	err := configstruct.Set(m, opt)
	if err != nil {
		return nil, err
	}
	if opt.RootFolderID == "" {
		opt.RootFolderID = rootFolderID
	}
	f := &Fs{
		name: name,
		root: root,
		opt:  *opt,
		m:    m,
		pacer: fs.NewPacer(ctx, pacer.NewDefault(
			pacer.MinSleep(minSleep),
			pacer.MaxSleep(maxSleep),
			pacer.DecayConstant(decayConstant),
		)),
	}
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)
	client := fshttp.NewClient(ctx)
	f.srv = rest.NewClient(client)
	f.authSrv = rest.NewClient(client)
	f.fileSrv = rest.NewClient(client)
	f.srv.SetHeader("Accept", "application/json, text/plain, */*")
	f.srv.SetHeader("CMS-DEVICE", "default")
	f.srv.SetHeader("Caller", "web")
	f.srv.SetHeader("Mcloud-Channel", "1000101")
	f.srv.SetHeader("Mcloud-Client", "10701")
	f.srv.SetHeader("Mcloud-Route", "001")
	f.srv.SetHeader("Mcloud-Version", "7.14.0")
	f.srv.SetHeader("X-Yun-Api-Version", "v1")
	f.srv.SetHeader("X-Yun-App-Channel", "10000034")
	f.srv.SetHeader("X-Yun-Channel-Source", "10000034")
	// The third field is the client type and it decides the largest file the
	// server accepts: 13 (PC) is 500 GB, 9 (web) and 2 (app) are only 50 GB.
	f.srv.SetHeader("X-Yun-Client-Info", "||13|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||dW5kZWZpbmVk||")
	f.srv.SetHeader("X-Yun-Module-Type", "100")
	f.srv.SetHeader("X-Yun-Svc-Type", "1")
	f.srv.SetHeader("x-DeviceInfo", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||")
	f.srv.SetHeader("x-huawei-channelSrc", "10000034")
	f.srv.SetHeader("x-inner-ntwk", "2")
	f.srv.SetHeader("x-m4c-caller", "PC")
	f.srv.SetHeader("x-m4c-src", "10002")
	f.srv.SetHeader("x-SvcType", "1")

	if err = f.authorise(ctx); err != nil {
		return nil, err
	}
	if err = f.findCloudHost(ctx); err != nil {
		return nil, err
	}

	f.dirCache = dircache.New(root, opt.RootFolderID, f)
	// Find the current root
	err = f.dirCache.FindRoot(ctx, false)
	if err != nil {
		// Assume it is a file
		newRoot, remote := dircache.SplitPath(root)
		newF := f.withRoot(newRoot)
		newF.dirCache = dircache.New(newRoot, opt.RootFolderID, newF)
		// Make new Fs which is the parent
		err = newF.dirCache.FindRoot(ctx, false)
		if err != nil {
			// No root so return old f
			return f, nil
		}
		_, err := newF.NewObject(ctx, remote)
		if err != nil {
			if errors.Is(err, fs.ErrorObjectNotFound) {
				// File doesn't exist so return old f
				return f, nil
			}
			return nil, err
		}
		// return an error with an fs which points to the parent
		return newF, fs.ErrorIsFile
	}
	return f, nil
}

// -------------------------------------------------------------------------
// Authentication

// parseAuthorization splits the Authorization token into its account, token
// and expiry parts.
//
// The token is base64 of "<domain>:<account>:<token>" and the token part
// contains pipe separated fields, the fourth of which is the expiry in
// milliseconds.
func parseAuthorization(auth string) (account, token string, expiry time.Time, err error) {
	decoded, err := base64.StdEncoding.DecodeString(auth)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("failed to decode authorization: %w", err)
	}
	splits := strings.Split(string(decoded), ":")
	if len(splits) < 3 {
		return "", "", time.Time{}, errors.New("authorization is invalid: expected 3 colon separated fields")
	}
	account, token = splits[1], splits[2]
	fields := strings.Split(token, "|")
	if len(fields) < 4 {
		return "", "", time.Time{}, errors.New("authorization is invalid: expected at least 4 pipe separated fields in the token")
	}
	ms, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return "", "", time.Time{}, errors.New("authorization is invalid: the expiry is not a number")
	}
	return account, token, time.UnixMilli(ms), nil
}

// setAuthorization records the token, saving it back to the config file when
// save is set.
func (f *Fs) setAuthorization(auth string, save bool) error {
	account, _, expiry, err := parseAuthorization(auth)
	if err != nil {
		return err
	}
	f.auth, f.account, f.expiry = auth, account, expiry
	f.opt.Authorization = auth
	if save && f.m != nil && fs.ConfigFileHasSection(f.name) {
		f.m.Set("authorization", auth)
	}
	return nil
}

// authorise makes sure the Fs has a usable authorization token, logging in or
// refreshing it as needed.
func (f *Fs) authorise(ctx context.Context) error {
	f.authMu.Lock()
	defer f.authMu.Unlock()
	if f.auth == "" {
		if err := f.login(ctx); err != nil {
			return err
		}
	}
	if time.Until(f.expiry) > refreshWindow {
		return nil
	}
	return f.refresh(ctx)
}

// login works out the authorization token from the configured credentials.
func (f *Fs) login(ctx context.Context) error {
	auth := strings.TrimSpace(f.opt.Authorization)
	if strings.HasPrefix(strings.ToLower(auth), "basic ") {
		return errors.New(`authorization should not include the "Basic " prefix`)
	}
	if auth != "" {
		return f.setAuthorization(auth, false)
	}
	cookies := strings.TrimSpace(f.opt.MailCookies)
	haveUsername := strings.TrimSpace(f.opt.Username) != ""
	havePassword := strings.TrimSpace(f.opt.Password) != ""
	if !haveUsername && !havePassword {
		if cookies == "" {
			return errors.New(`no credentials configured - set "authorization" or "mail_cookies"`)
		}
		return f.cookieLogin(ctx, cookies)
	}
	if cookies == "" {
		return errors.New(`"mail_cookies" must be set along with username and password`)
	}
	// A cookie login doesn't need the password so try it first
	err := f.cookieLogin(ctx, cookies)
	if err == nil {
		return nil
	}
	fs.Debugf(f, "Cookie login failed, falling back to password login: %v", err)
	return f.passwordLogin(ctx, cookies)
}

// refresh renews the authorization token, falling back to a full login when
// the configured credentials allow it.
func (f *Fs) refresh(ctx context.Context) error {
	account, token, expiry, err := parseAuthorization(f.auth)
	if err != nil {
		return err
	}
	if !time.Now().Before(expiry) {
		fs.Debugf(f, "Authorization token expired at %v, logging in again", expiry)
		return f.relogin(ctx)
	}
	reqBody := "<root><token>" + token + "</token><account>" + account + "</account><clienttype>656</clienttype></root>"
	var resp *http.Response
	err = f.pacer.Call(func() (bool, error) {
		resp, err = f.authSrv.Call(ctx, &rest.Opts{
			Method:      "POST",
			RootURL:     tokenRefreshURL,
			Body:        strings.NewReader(reqBody),
			ContentType: "application/xml",
		})
		return shouldRetry(ctx, resp, err)
	})
	if err == nil {
		var out api.RefreshTokenResp
		err = xml.NewDecoder(resp.Body).Decode(&out)
		closeErr := resp.Body.Close()
		if closeErr != nil {
			fs.Debugf(f, "Failed to close the token refresh response: %v", closeErr)
		}
		if err == nil {
			if out.Return == "0" {
				newAuth := base64.StdEncoding.EncodeToString([]byte("pc:" + account + ":" + out.Token))
				return f.setAuthorization(newAuth, true)
			}
			err = fmt.Errorf("failed to refresh token: %s", out.Desc)
		}
	}
	fs.Debugf(f, "Failed to refresh token: %v", err)
	return f.relogin(ctx)
}

// relogin logs in from scratch, when the configured credentials allow it.
func (f *Fs) relogin(ctx context.Context) error {
	cookies := strings.TrimSpace(f.opt.MailCookies)
	if cookies == "" {
		return errors.New("the authorization token has expired and no credentials are configured to renew it")
	}
	return f.passwordLogin(ctx, cookies)
}

// cookieLogin logs in using the mail cookies alone.
func (f *Fs) cookieLogin(ctx context.Context, cookies string) error {
	sid := cookieValue(cookies, "Os_SSo_Sid")
	rmkey := cookieValue(cookies, "RMKEY")
	if sid == "" || rmkey == "" {
		return errors.New("mail_cookies must contain Os_SSo_Sid and RMKEY for a cookie login")
	}
	return f.loginWithSID(ctx, sid, rmkey)
}

// passwordLogin logs in with the username and password.
func (f *Fs) passwordLogin(ctx context.Context, cookies string) error {
	if f.opt.Username == "" || f.opt.Password == "" || cookies == "" {
		return errors.New("username, password and mail_cookies must all be set for a password login")
	}
	sid, jar, err := f.step1PasswordLogin(ctx, cookies)
	if err != nil {
		return err
	}
	rmkey := jar["RMKEY"]
	if rmkey == "" {
		return errors.New("the login did not provide an RMKEY so it can't be completed")
	}
	return f.loginWithSID(ctx, sid, rmkey)
}

// loginWithSID swaps a mail session for an authorization token.
func (f *Fs) loginWithSID(ctx context.Context, sid, rmkey string) error {
	artifact, err := f.step2GetArtifact(ctx, sid, rmkey)
	if err != nil {
		return err
	}
	auth, err := f.step3ThirdPartyLogin(ctx, artifact)
	if err != nil {
		return err
	}
	return f.setAuthorization(auth, true)
}

// step1PasswordLogin logs into the mail system and returns the session id
// along with the cookies collected on the way.
func (f *Fs) step1PasswordLogin(ctx context.Context, cookies string) (sid string, jar map[string]string, err error) {
	jar = parseCookies(cookies)

	// Fetch a JSESSIONID first so the login POST is accepted. The status is
	// ignored as the login endpoints answer with redirects.
	resp, err := f.authSrv.Call(ctx, &rest.Opts{
		Method:       "GET",
		RootURL:      passwordLoginURL,
		NoRedirect:   true,
		IgnoreStatus: true,
	})
	if err != nil {
		return "", jar, fmt.Errorf("failed to fetch the login page: %w", err)
	}
	mergeResponseCookies(jar, resp)
	_ = resp.Body.Close()

	form := url.Values{}
	form.Set("UserName", f.opt.Username)
	form.Set("passOld", "")
	form.Set("auto", "on")
	form.Set("Password", sha1Hash("fetion.com.cn:"+f.opt.Password))
	form.Set("webIndexPagePwdLogin", "1")
	form.Set("pwdType", "1")
	form.Set("clientId", "1003")
	form.Set("authType", "2")

	resp, err = f.authSrv.Call(ctx, &rest.Opts{
		Method:      "POST",
		RootURL:     passwordLoginURL,
		Body:        strings.NewReader(form.Encode()),
		ContentType: "application/x-www-form-urlencoded",
		ExtraHeaders: map[string]string{
			"Cookie":     formatCookies(jar),
			"Origin":     "https://mail.10086.cn",
			"Referer":    "https://mail.10086.cn/default.html",
			"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
		},
		NoRedirect:   true,
		IgnoreStatus: true,
	})
	if err != nil {
		return "", jar, fmt.Errorf("failed to log in: %w", err)
	}
	mergeResponseCookies(jar, resp)
	location := resp.Header.Get("Location")
	_ = resp.Body.Close()

	if location != "" {
		// The operator raises a risk control challenge instead of letting the
		// login through
		if match := regexp.MustCompile(`ec=([^&]*)`).FindStringSubmatch(location); match != nil {
			return "", jar, fmt.Errorf("the login was blocked by risk control (%s)", match[0])
		}
		if match := regexp.MustCompile(`sid=([^&]*)`).FindStringSubmatch(location); match != nil {
			sid = match[1]
		}
		if match := regexp.MustCompile(`cguid=([^&]*)`).FindStringSubmatch(location); match != nil {
			jar["cguid"] = match[1]
		}
	}
	if sid == "" {
		sid = jar["Os_SSo_Sid"]
	}
	if sid == "" {
		return "", jar, errors.New("could not find the session id in the login response")
	}
	return sid, jar, nil
}

// step2GetArtifact exchanges the mail session for a one time password.
func (f *Fs) step2GetArtifact(ctx context.Context, sid, rmkey string) (string, error) {
	params := url.Values{}
	params.Set("func", "umc:getArtifact")
	params.Set("sid", sid)
	params.Set("cguid", strconv.FormatInt(time.Now().UnixMilli(), 10))

	resp, err := f.authSrv.Call(ctx, &rest.Opts{
		Method:     "POST",
		RootURL:    artifactURL,
		Parameters: params,
		ExtraHeaders: map[string]string{
			"Cookie":       "RMKEY=" + rmkey,
			"Content-Type": "text/xml; charset=utf-8",
			"User-Agent":   "okhttp/4.12.0",
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to exchange the session for a token: %w", err)
	}
	body, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		fs.Debugf(f, "Failed to close the token exchange response: %v", closeErr)
	}
	artifact := jsonValue(body, "var", "artifact")
	if artifact == "" {
		return "", fmt.Errorf("no artifact in the token exchange response (code %s)", jsonValue(body, "code"))
	}
	return artifact, nil
}

// step3ThirdPartyLogin swaps the one time password for an authorization token.
func (f *Fs) step3ThirdPartyLogin(ctx context.Context, artifact string) (string, error) {
	key1, err := hex.DecodeString(keyHex1)
	if err != nil {
		return "", err
	}
	key2, err := hex.DecodeString(keyHex2)
	if err != nil {
		return "", err
	}

	// json.Marshal sorts the keys of maps at every level which is what this
	// API expects
	reqBody, err := json.Marshal(map[string]any{
		"clientkey_decrypt": "l3TryM&Q+X7@dzwk)qP",
		"clienttype":        "886",
		"cpid":              "507",
		"dycpwd":            artifact,
		"extInfo":           map[string]any{"ifOpenAccount": "0"},
		"loginMode":         "0",
		"msisdn":            f.opt.Username,
		"pintype":           "13",
		"secinfo":           strings.ToUpper(sha1Hash("fetion.com.cn:" + artifact)),
		"version":           "20250901",
	})
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err = rand.Read(iv); err != nil {
		return "", fmt.Errorf("failed to generate an IV: %w", err)
	}
	encrypted, err := aesCbcEncrypt(reqBody, key1, iv)
	if err != nil {
		return "", err
	}
	payload := base64.StdEncoding.EncodeToString(append(iv, encrypted...))

	resp, err := f.authSrv.Call(ctx, &rest.Opts{
		Method:      "POST",
		RootURL:     thirdLoginURL,
		Body:        strings.NewReader(payload),
		ContentType: "text/plain;charset=UTF-8",
		ExtraHeaders: map[string]string{
			"hcy-cool-flag":       "1",
			"x-huawei-channelSrc": "10246600",
			"x-sdk-channelSrc":    "",
			"x-MM-Source":         "0",
			"x-UserAgent":         "android|23116PN5BC|android15|1.2.6|||1440x3200|10246600",
			"x-DeviceInfo":        "4|127.0.0.1|5|1.2.6|Xiaomi|23116PN5BC||02-00-00-00-00-00|android 15|1440x3200|android|||",
			"User-Agent":          "okhttp/3.12.2",
		},
	})
	if err != nil {
		return "", fmt.Errorf("single sign on failed: %w", err)
	}
	body, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		fs.Debugf(f, "Failed to close the single sign on response: %v", closeErr)
	}

	// The response is a base64 blob of an IV followed by the ciphertext
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
	if err != nil {
		return "", fmt.Errorf("failed to decode the single sign on response: %w", err)
	}
	if len(raw) < 2*aes.BlockSize {
		return "", errors.New("the single sign on response is too short")
	}
	layer1, err := aesCbcDecrypt(raw[aes.BlockSize:], key1, raw[:aes.BlockSize])
	if err != nil {
		return "", fmt.Errorf("failed to decrypt the single sign on response: %w", err)
	}
	inner, err := hex.DecodeString(jsonValue(layer1, "data"))
	if err != nil {
		return "", fmt.Errorf("failed to decode the inner data: %w", err)
	}
	layer2, err := aesEcbDecrypt(inner, key2)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt the inner data: %w", err)
	}
	authToken := jsonValue(layer2, "authToken")
	account := jsonValue(layer2, "account")
	if authToken == "" || account == "" {
		return "", errors.New("no authToken in the single sign on response")
	}
	return base64.StdEncoding.EncodeToString([]byte("pc:" + account + ":" + authToken)), nil
}

// findCloudHost looks up the host serving the personal cloud for this account.
func (f *Fs) findCloudHost(ctx context.Context) error {
	var out api.RoutePolicyResp
	err := f.routeCall(ctx, &api.RoutePolicyReq{
		UserInfo: api.UserInfo{
			UserType:    1,
			AccountType: 1,
			AccountName: f.account,
		},
		ModAddrType: 1,
	}, &out)
	if err != nil {
		return err
	}
	for _, policy := range out.Data.RoutePolicyList {
		if policy.ModName == "personal" && policy.HttpsUrl != "" {
			f.cloudHost = strings.TrimRight(policy.HttpsUrl, "/")
			return nil
		}
	}
	return errors.New("could not find the personal cloud host for this account")
}

// routeCall makes a signed call to the routing API.
func (f *Fs) routeCall(ctx context.Context, request, response any) (err error) {
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to marshal the request: %w", err)
	}
	randStr := random.String(16)
	ts := time.Now().Format(signTimeFormat)
	opts := rest.Opts{
		Method:      "POST",
		RootURL:     routePolicyURL,
		ContentType: "application/json",
		ExtraHeaders: map[string]string{
			"Authorization":  "Basic " + f.auth,
			"Mcloud-Channel": "1000101",
			"Mcloud-Client":  "10701",
			"Mcloud-Sign":    fmt.Sprintf("%s,%s,%s", ts, randStr, calSign(string(body), ts, randStr)),
			"Mcloud-Version": "7.14.0",
			"Origin":         "https://yun.139.com",
			"Referer":        "https://yun.139.com/w/",
			"x-SvcType":      "1",
			"x-inner-ntwk":   "2",
			"x-m4c-caller":   "PC",
			"x-m4c-src":      "10002",
		},
	}
	var resp *http.Response
	err = f.pacer.Call(func() (bool, error) {
		opts.Body = bytes.NewReader(body)
		resp, err = f.authSrv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return err
	}
	defer fs.CheckClose(resp.Body, &err)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var envelope api.BaseResp
	if err = json.Unmarshal(respBody, &envelope); err != nil {
		return fmt.Errorf("failed to decode the routing response: %w", err)
	}
	if !envelope.Success {
		return errFromMessage(envelope.Code, envelope.Message)
	}
	if response != nil {
		if err = json.Unmarshal(respBody, response); err != nil {
			return fmt.Errorf("failed to decode the routing response: %w", err)
		}
	}
	return nil
}

// -------------------------------------------------------------------------
// Request plumbing

// call makes a signed request to the personal cloud API and decodes the
// response into response, which must embed api.BaseResp.
func (f *Fs) call(ctx context.Context, endpoint string, request, response any) (err error) {
	if err = f.authorise(ctx); err != nil {
		return err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to marshal the request: %w", err)
	}
	randStr := random.String(16)
	ts := time.Now().Format(signTimeFormat)
	opts := rest.Opts{
		Method:      "POST",
		RootURL:     f.cloudHost,
		Path:        endpoint,
		ContentType: "application/json",
		ExtraHeaders: map[string]string{
			"Authorization": "Basic " + f.auth,
			"Mcloud-Sign":   fmt.Sprintf("%s,%s,%s", ts, randStr, calSign(string(body), ts, randStr)),
		},
	}
	var resp *http.Response
	err = f.pacer.Call(func() (bool, error) {
		// A fresh reader each time so a retry sends the body again
		opts.Body = bytes.NewReader(body)
		resp, err = f.srv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return err
	}
	defer fs.CheckClose(resp.Body, &err)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var envelope api.BaseResp
	if err = json.Unmarshal(respBody, &envelope); err != nil {
		return fmt.Errorf("failed to decode the response: %w", err)
	}
	if !envelope.Success {
		return errFromMessage(envelope.Code, envelope.Message)
	}
	if response != nil {
		if err = json.Unmarshal(respBody, response); err != nil {
			return fmt.Errorf("failed to decode the response: %w", err)
		}
	}
	return nil
}

// shouldRetry returns a boolean as to whether this resp and err deserve to be
// retried. It returns the err as a convenience.
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// errFromMessage converts an API error into one of rclone's sentinel errors
// where the message makes that possible.
func errFromMessage(code, message string) error {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(message, "不存在") || strings.Contains(lower, "not exist") || strings.Contains(lower, "not found"):
		return fs.ErrorObjectNotFound
	case strings.Contains(message, "没有权限") || strings.Contains(lower, "permission"):
		return fs.ErrorPermissionDenied
	case strings.Contains(message, "已存在") || strings.Contains(lower, "already exist"):
		return fs.ErrorDirExists
	}
	if message == "" {
		message = "unknown error"
	}
	return fmt.Errorf("%s (code %s)", message, code)
}

// encodeURIComponent mimics the JavaScript function of the same name used by
// the official web client when it computes the request signature.
func encodeURIComponent(str string) string {
	r := url.QueryEscape(str)
	r = strings.ReplaceAll(r, "+", "%20")
	r = strings.ReplaceAll(r, "%21", "!")
	r = strings.ReplaceAll(r, "%27", "'")
	r = strings.ReplaceAll(r, "%28", "(")
	r = strings.ReplaceAll(r, "%29", ")")
	r = strings.ReplaceAll(r, "%2A", "*")
	return r
}

// calSign returns the mcloud-sign value for a request body.
//
// The body is percent encoded, its characters are sorted and base64 encoded,
// and then hashed together with the timestamp and a random string.
func calSign(body, ts, randStr string) string {
	body = encodeURIComponent(body)
	runes := strings.Split(body, "")
	sort.Strings(runes)
	body = base64.StdEncoding.EncodeToString([]byte(strings.Join(runes, "")))
	return strings.ToUpper(md5Hex(md5Hex(body) + md5Hex(ts+":"+randStr)))
}

// md5Hex returns the lower case hex MD5 of s
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// -------------------------------------------------------------------------
// Personal cloud helpers

// listItems lists the raw items in the folder with the given ID.
func (f *Fs) listItems(ctx context.Context, dirID string) ([]api.FileItem, error) {
	var items []api.FileItem
	cursor := ""
	for {
		req := &api.ListReq{
			ImageThumbnailStyleList: []string{"Small", "Large"},
			OrderBy:                 "updated_at",
			OrderDirection:          "DESC",
			PageInfo: api.PageInfo{
				PageCursor: cursor,
				PageSize:   listPageSize,
			},
			ParentFileId: dirID,
		}
		var resp api.ListResp
		err := f.call(ctx, "/file/list", req, &resp)
		if err != nil {
			// The API reports a missing folder the same way as a missing file
			if errors.Is(err, fs.ErrorObjectNotFound) {
				return nil, fs.ErrorDirNotFound
			}
			return nil, err
		}
		items = append(items, resp.Data.Items...)
		cursor = resp.Data.NextPageCursor
		if cursor == "" {
			return items, nil
		}
	}
}

// createFolder makes a folder inside dirID and returns its ID.
func (f *Fs) createFolder(ctx context.Context, dirID, name string) (string, error) {
	var resp api.CreateFileResp
	err := f.call(ctx, "/file/create", &api.CreateFolderReq{
		ParentFileId:   dirID,
		Name:           name,
		Description:    "",
		Type:           api.TypeFolder,
		FileRenameMode: "force_rename",
	}, &resp)
	if err != nil {
		return "", err
	}
	if resp.Data.FileId != "" {
		return resp.Data.FileId, nil
	}
	// Some folders are created without their ID being returned so look it up
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.IsDir() && item.Name == name {
			return item.FileId, nil
		}
	}
	return "", fmt.Errorf("could not find the ID of the folder %q which was just created", name)
}

// getDownloadURL returns a URL which can be used to download the file.
func (f *Fs) getDownloadURL(ctx context.Context, id string) (string, error) {
	var resp api.GetDownloadUrlResp
	err := f.call(ctx, "/file/getDownloadUrl", &api.GetDownloadUrlReq{FileId: id}, &resp)
	if err != nil {
		return "", err
	}
	if resp.Data.CdnUrl != "" {
		return resp.Data.CdnUrl, nil
	}
	if resp.Data.Url == "" {
		return "", errors.New("no download URL in the response")
	}
	return resp.Data.Url, nil
}

// trash moves the files and folders with the given IDs into the recycle bin.
func (f *Fs) trash(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return f.call(ctx, "/recyclebin/batchTrash", &api.BatchFileReq{FileIds: ids}, nil)
}

// rename changes the name of the file or folder with the given ID.
func (f *Fs) rename(ctx context.Context, id, name string) error {
	return f.call(ctx, "/file/update", &api.UpdateReq{
		FileId:      id,
		Name:        name,
		Description: "",
	}, nil)
}

// collectIDs returns the IDs of everything below dirID, including folders.
func (f *Fs) collectIDs(ctx context.Context, dirID string) ([]string, error) {
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.IsDir() {
			childIDs, err := f.collectIDs(ctx, item.FileId)
			if err != nil {
				return nil, err
			}
			ids = append(ids, childIDs...)
		}
		ids = append(ids, item.FileId)
	}
	return ids, nil
}

// confirmName makes sure the file with the given ID is called leaf inside
// dir. The server gives a clashing name a suffix so this puts the name back to
// what rclone expects, removing whatever else was holding the name.
func (f *Fs) confirmName(ctx context.Context, remote, dirID, leaf, id string) error {
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return err
	}
	var current, clash string
	clashIsDir := false
	for _, item := range items {
		name := f.opt.Enc.ToStandardName(item.Name)
		switch {
		case item.FileId == id:
			current = name
		case name == leaf:
			clash, clashIsDir = item.FileId, item.IsDir()
		}
	}
	if current == "" {
		return fs.ErrorObjectNotFound
	}
	if current == leaf {
		return nil
	}
	fs.Debugf(f, "Server renamed %q to %q to avoid a clash, putting the name back", remote, current)
	if clash != "" {
		if clashIsDir {
			return fmt.Errorf("%q already exists as a directory", remote)
		}
		if err = f.trash(ctx, []string{clash}); err != nil {
			return err
		}
		// Give the server a moment to release the name
		time.Sleep(500 * time.Millisecond)
	}
	return f.rename(ctx, id, f.opt.Enc.FromStandardName(leaf))
}

// findNewID returns the ID of the file which appeared in dirID without being
// in the before set.
func (f *Fs) findNewID(ctx context.Context, dirID string, before map[string]struct{}) (string, error) {
	for try := 0; try < 5; try++ {
		if try != 0 {
			time.Sleep(300 * time.Millisecond)
		}
		items, err := f.listItems(ctx, dirID)
		if err != nil {
			return "", err
		}
		for _, item := range items {
			if item.IsDir() {
				continue
			}
			if _, found := before[item.FileId]; !found {
				return item.FileId, nil
			}
		}
	}
	return "", errors.New("could not find the new file after the server side operation")
}

// itemIDs returns the IDs of the items in a folder so new ones can be spotted
func (f *Fs) itemIDs(ctx context.Context, dirID string) (map[string]struct{}, error) {
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]struct{}, len(items))
	for _, item := range items {
		ids[item.FileId] = struct{}{}
	}
	return ids, nil
}

// -------------------------------------------------------------------------
// Fs interface

// List the objects and directories in dir into entries
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		remote := path.Join(dir, f.opt.Enc.ToStandardName(item.Name))
		if item.IsDir() {
			entry := fs.NewDir(remote, parsePersonalTime(item.UpdatedAt)).SetID(item.FileId)
			entries = append(entries, entry)
		} else {
			entries = append(entries, &Object{
				fs:      f,
				remote:  remote,
				id:      item.FileId,
				size:    item.Size,
				modTime: parsePersonalTime(item.UpdatedAt),
				hash:    fileHash(&item),
			})
		}
	}
	return entries, nil
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (pathIDOut string, found bool, err error) {
	items, err := f.listItems(ctx, pathID)
	if err != nil {
		return "", false, err
	}
	for _, item := range items {
		if item.IsDir() && f.opt.Enc.ToStandardName(item.Name) == leaf {
			return item.FileId, true, nil
		}
	}
	return "", false, nil
}

// CreateDir makes a directory with pathID as parent and name leaf
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (newID string, err error) {
	return f.createFolder(ctx, pathID, f.opt.Enc.FromStandardName(leaf))
}

// NewObject finds the Object at remote
//
// If remote points to a directory then it returns ErrorIsDir.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	leaf, dirID, err := f.dirCache.FindPath(ctx, remote, false)
	if err != nil {
		if errors.Is(err, fs.ErrorDirNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if f.opt.Enc.ToStandardName(item.Name) != leaf {
			continue
		}
		if item.IsDir() {
			return nil, fs.ErrorIsDir
		}
		return &Object{
			fs:      f,
			remote:  remote,
			id:      item.FileId,
			size:    item.Size,
			modTime: parsePersonalTime(item.UpdatedAt),
			hash:    fileHash(&item),
		}, nil
	}
	return nil, fs.ErrorObjectNotFound
}

// Mkdir makes the directory (container, bucket)
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, dir, true)
	return err
}

// Rmdir removes the directory (container, bucket) if empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	if dir == "" {
		return errors.New("can't remove the root directory")
	}
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	items, err := f.listItems(ctx, dirID)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	if err = f.trash(ctx, []string{dirID}); err != nil {
		return err
	}
	f.dirCache.FlushDir(dir)
	return nil
}

// Purge all files in the directory specified
func (f *Fs) Purge(ctx context.Context, dir string) error {
	if dir == "" {
		return errors.New("can't purge the root directory")
	}
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	ids, err := f.collectIDs(ctx, dirID)
	if err != nil {
		return err
	}
	ids = append(ids, dirID)
	for len(ids) > 0 {
		n := min(maxPartsPerRequest, len(ids))
		if err = f.trash(ctx, ids[:n]); err != nil {
			return err
		}
		ids = ids[n:]
	}
	f.dirCache.FlushDir(dir)
	return nil
}

// DirCacheFlush resets the directory cache - used in testing as an optional
// interface
func (f *Fs) DirCacheFlush() {
	f.dirCache.ResetRoot()
}

// -------------------------------------------------------------------------
// Upload

// partSize returns the size of each part of a multi part upload
func (f *Fs) partSize(size int64) int64 {
	if f.opt.PartSize > 0 {
		return int64(f.opt.PartSize)
	}
	if size > int64(largeFileCutoff) {
		return int64(largePartSize)
	}
	return int64(defaultPartSize)
}

// makePartInfos works out the layout of the parts of a file of the given size
func makePartInfos(size, partSize int64) []api.PartInfo {
	if partSize <= 0 {
		partSize = 1
	}
	parts := (size + partSize - 1) / partSize
	if parts == 0 {
		parts = 1
	}
	partInfos := make([]api.PartInfo, 0, parts)
	for i := int64(0); i < parts; i++ {
		offset := i * partSize
		partInfos = append(partInfos, api.PartInfo{
			PartNumber:      i + 1,
			PartSize:        min(partSize, size-offset),
			ParallelHashCtx: api.ParallelHashCtx{PartOffset: offset},
		})
	}
	return partInfos
}

// spoolToTempFile buffers the reader into a temporary file so that it can be
// hashed and then read again. The caller must close and remove the file.
func spoolToTempFile(ctx context.Context, in io.Reader) (tmp *os.File, size int64, sum string, err error) {
	tmp, err = os.CreateTemp("", "rclone-139-")
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to create a temporary file: %w", err)
	}
	cleanup := func() {
		if closeErr := tmp.Close(); closeErr != nil {
			fs.Debugf(nil, "Failed to close temporary file: %v", closeErr)
		}
		if removeErr := os.Remove(tmp.Name()); removeErr != nil {
			fs.Debugf(nil, "Failed to remove temporary file: %v", removeErr)
		}
	}
	hasher := sha256.New()
	size, err = io.Copy(io.MultiWriter(tmp, hasher), in)
	if err != nil {
		cleanup()
		return nil, 0, "", fmt.Errorf("failed to buffer the input: %w", err)
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, "", err
	}
	if err = ctx.Err(); err != nil {
		cleanup()
		return nil, 0, "", err
	}
	return tmp, size, hex.EncodeToString(hasher.Sum(nil)), nil
}

// Put the Object into the container
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.put(ctx, in, src, src.Remote(), options...)
}

// put uploads in to remote and returns the resulting Object
func (f *Fs) put(ctx context.Context, in io.Reader, src fs.ObjectInfo, remote string, options ...fs.OpenOption) (*Object, error) {
	leaf, dirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	size := src.Size()
	fs.FixRangeOption(options, size)
	sum, err := src.Hash(ctx, hash.SHA256)
	if err != nil {
		sum = ""
	}
	// The API needs the SHA256 of the whole file before the upload starts so
	// when the source can't supply one the input has to be buffered.
	if size < 0 || sum == "" {
		fs.Debugf(f, "Buffering the input to a temporary file so it can be hashed")
		tmp, tmpSize, tmpSum, err := spoolToTempFile(ctx, in)
		if err != nil {
			return nil, err
		}
		defer func() {
			if closeErr := tmp.Close(); closeErr != nil {
				fs.Debugf(f, "Failed to close temporary file: %v", closeErr)
			}
			if removeErr := os.Remove(tmp.Name()); removeErr != nil {
				fs.Debugf(f, "Failed to remove temporary file: %v", removeErr)
			}
		}()
		in, size, sum = tmp, tmpSize, tmpSum
	}

	partSize := f.partSize(size)
	partInfos := makePartInfos(size, partSize)
	firstPartInfos := partInfos
	if len(firstPartInfos) > maxPartsPerRequest {
		firstPartInfos = firstPartInfos[:maxPartsPerRequest]
	}

	name := f.opt.Enc.FromStandardName(leaf)
	var createResp api.CreateFileResp
	err = f.call(ctx, "/file/create", &api.CreateFileReq{
		ContentHash:          sum,
		ContentHashAlgorithm: "SHA256",
		ContentType:          "application/octet-stream",
		ParallelUpload:       false,
		PartInfos:            firstPartInfos,
		Size:                 size,
		ParentFileId:         dirID,
		Name:                 name,
		Type:                 api.TypeFile,
		FileRenameMode:       "auto_rename",
	}, &createResp)
	if err != nil {
		return nil, err
	}
	if createResp.Data.Exist {
		// The server already holds an identical file
		fs.Debugf(f, "The server already has a file with the same checksum")
		return f.newObjectFromID(ctx, remote, createResp.Data.FileId, size, sum)
	}
	if uploadParts := createResp.Data.PartInfos; uploadParts != nil {
		for i := maxPartsPerRequest; i < len(partInfos); i += maxPartsPerRequest {
			var moreResp api.GetUploadUrlResp
			err = f.call(ctx, "/file/getUploadUrl", &api.GetUploadUrlReq{
				FileId:    createResp.Data.FileId,
				UploadId:  createResp.Data.UploadId,
				PartInfos: partInfos[i:min(i+maxPartsPerRequest, len(partInfos))],
				CommonAccountInfo: api.CommonAccountInfo{
					Account:     f.account,
					AccountType: 1,
				},
			}, &moreResp)
			if err != nil {
				return nil, err
			}
			uploadParts = append(uploadParts, moreResp.Data.PartInfos...)
		}
		if len(uploadParts) != len(partInfos) {
			return nil, fmt.Errorf("server returned %d part URLs for a %d part upload", len(uploadParts), len(partInfos))
		}
		for _, uploadPart := range uploadParts {
			index := uploadPart.PartNumber - 1
			if index < 0 || index >= len(partInfos) {
				return nil, fmt.Errorf("server returned an unknown part number %d", uploadPart.PartNumber)
			}
			if err = f.putPart(ctx, uploadPart.UploadUrl, in, partInfos[index]); err != nil {
				return nil, err
			}
		}
		err = f.call(ctx, "/file/complete", &api.CompleteReq{
			ContentHash:          sum,
			ContentHashAlgorithm: "SHA256",
			FileId:               createResp.Data.FileId,
			UploadId:             createResp.Data.UploadId,
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	if createResp.Data.FileName != "" && createResp.Data.FileName != name {
		if err = f.confirmName(ctx, remote, dirID, leaf, createResp.Data.FileId); err != nil {
			return nil, err
		}
	}
	return f.newObjectFromID(ctx, remote, createResp.Data.FileId, size, sum)
}

// putPart uploads one part of a file to its signed URL
func (f *Fs) putPart(ctx context.Context, uploadURL string, in io.Reader, part api.PartInfo) error {
	if part.PartSize <= 0 {
		return nil
	}
	opts := rest.Opts{
		Method:        "PUT",
		RootURL:       uploadURL,
		ContentLength: &part.PartSize,
		ContentType:   "application/octet-stream",
		ExtraHeaders: map[string]string{
			"Origin":  "https://yun.139.com",
			"Referer": "https://yun.139.com/",
		},
		NoResponse: true,
	}
	// A part can't be retried once the reader has been partly consumed
	call := f.pacer.Call
	if _, seekable := in.(io.ReadSeeker); !seekable {
		call = f.pacer.CallNoRetry
	}
	return call(func() (bool, error) {
		if seeker, ok := in.(io.ReadSeeker); ok {
			if _, err := seeker.Seek(part.ParallelHashCtx.PartOffset, io.SeekStart); err != nil {
				return false, err
			}
		}
		opts.Body = io.LimitReader(in, part.PartSize)
		resp, err := f.fileSrv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
}

// newObjectFromID returns the Object for a file whose ID is known, looking it
// up when the ID isn't known.
func (f *Fs) newObjectFromID(ctx context.Context, remote, id string, size int64, hash string) (*Object, error) {
	if id == "" {
		obj, err := f.NewObject(ctx, remote)
		if err != nil {
			return nil, err
		}
		return obj.(*Object), nil
	}
	return &Object{
		fs:      f,
		remote:  remote,
		id:      id,
		size:    size,
		modTime: time.Now(),
		hash:    hash,
	}, nil
}

// -------------------------------------------------------------------------
// Server side operations

// Copy src to this remote using server-side copy operations
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't copy - not same remote type")
		return nil, fs.ErrorCantCopy
	}
	if srcObj.fs.cloudHost != f.cloudHost {
		fs.Debugf(src, "Can't copy - the source is on a different account")
		return nil, fs.ErrorCantCopy
	}
	leaf, dirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	before, err := f.itemIDs(ctx, dirID)
	if err != nil {
		return nil, err
	}
	err = f.call(ctx, "/file/batchCopy", &api.BatchMoveReq{
		FileIds:        []string{srcObj.id},
		ToParentFileId: dirID,
	}, nil)
	if err != nil {
		return nil, err
	}
	newID, err := f.findNewID(ctx, dirID, before)
	if err != nil {
		// The copy can't be identified so let rclone fall back to a manual
		// copy rather than failing outright
		fs.Debugf(f, "%v - falling back to a manual copy", err)
		return nil, fs.ErrorCantCopy
	}
	if err = f.confirmName(ctx, remote, dirID, leaf, newID); err != nil {
		return nil, err
	}
	return f.newObjectFromID(ctx, remote, newID, srcObj.size, srcObj.hash)
}

// Move src to this remote using server-side move operations
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote type")
		return nil, fs.ErrorCantMove
	}
	if srcObj.fs.cloudHost != f.cloudHost {
		fs.Debugf(src, "Can't move - the source is on a different account")
		return nil, fs.ErrorCantMove
	}
	leaf, dirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	err = f.call(ctx, "/file/batchMove", &api.BatchMoveReq{
		FileIds:        []string{srcObj.id},
		ToParentFileId: dirID,
	}, nil)
	if err != nil {
		return nil, err
	}
	if err = f.confirmName(ctx, remote, dirID, leaf, srcObj.id); err != nil {
		return nil, err
	}
	return f.newObjectFromID(ctx, remote, srcObj.id, srcObj.size, srcObj.hash)
}

// DirMove moves src, srcRemote to this remote at dstRemote using server-side
// move operations
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(src, "Can't move directory - not same remote type")
		return fs.ErrorCantDirMove
	}
	if srcFs.cloudHost != f.cloudHost {
		fs.Debugf(src, "Can't move directory - the source is on a different account")
		return fs.ErrorCantDirMove
	}
	srcID, _, _, dstParentID, _, err := f.dirCache.DirMove(ctx, srcFs.dirCache, srcFs.root, srcRemote, f.root, dstRemote)
	if err != nil {
		return err
	}
	err = f.call(ctx, "/file/batchMove", &api.BatchMoveReq{
		FileIds:        []string{srcID},
		ToParentFileId: dstParentID,
	}, nil)
	if err != nil {
		return err
	}
	srcFs.dirCache.FlushDir(srcRemote)
	return nil
}

// -------------------------------------------------------------------------
// Object interface

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info {
	return o.fs
}

// String returns a string version of the object
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return o.remote
}

// ModTime returns the modification date of the file
func (o *Object) ModTime(ctx context.Context) time.Time {
	return o.modTime
}

// Size returns the size of the file
func (o *Object) Size() int64 {
	return o.size
}

// Storable returns whether this object is storable
func (o *Object) Storable() bool {
	return true
}

// Hash returns the selected checksum of the file
//
// Only SHA256 is supported. It comes out of the listing so costs nothing, but
// it is blank for files whose checksum the server doesn't know, which makes
// rclone fall back to comparing sizes for those.
func (o *Object) Hash(ctx context.Context, ty hash.Type) (string, error) {
	if ty != hash.SHA256 {
		return "", hash.ErrUnsupported
	}
	return o.hash, nil
}

// SetModTime sets the metadata on the object to set the modification date
//
// The API doesn't allow the modification time to be set, so this always
// returns fs.ErrorCantSetModTime.
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

// Open opens the file for read. Call Close() on the returned io.ReadCloser
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	downloadURL, err := o.fs.getDownloadURL(ctx, o.id)
	if err != nil {
		return nil, err
	}
	fs.FixRangeOption(options, o.size)
	opts := rest.Opts{
		Method:  "GET",
		RootURL: downloadURL,
		Options: options,
	}
	var resp *http.Response
	err = o.fs.pacer.Call(func() (bool, error) {
		resp, err = o.fs.fileSrv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Update the object with the contents of the io.Reader
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	newObj, err := o.fs.put(ctx, in, src, o.remote, options...)
	if err != nil {
		return err
	}
	*o = *newObj
	return nil
}

// Remove this object
func (o *Object) Remove(ctx context.Context) error {
	return o.fs.trash(ctx, []string{o.id})
}

// -------------------------------------------------------------------------
// Small helpers

// fileHash returns the SHA256 the server holds for a file, or "" if it hasn't
// recorded one. Only SHA256 is accepted, so a checksum made with any other
// algorithm is never mistaken for one.
func fileHash(item *api.FileItem) string {
	if !strings.EqualFold(item.ContentHashAlgorithm, "sha256") {
		return ""
	}
	return item.ContentHash
}

// parsePersonalTime parses a timestamp from the personal cloud API. The
// format is not documented so several are tried and an unparsable time is
// reported as the zero time.
func parsePersonalTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999-07:00",
		"2006-01-02T15:04:05-07:00",
		time.RFC3339,
		"2006-01-02 15:04:05",
		"20060102150405",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	fs.Debugf(nil, "Failed to parse time %q", s)
	return time.Time{}
}

// jsonValue returns a nested string field from a JSON document
func jsonValue(data []byte, keys ...string) string {
	current := data
	for i, key := range keys {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(current, &fields); err != nil {
			return ""
		}
		value, ok := fields[key]
		if !ok {
			return ""
		}
		if i == len(keys)-1 {
			var s string
			if err := json.Unmarshal(value, &s); err != nil {
				return ""
			}
			return s
		}
		current = value
	}
	return ""
}

// parseCookies parses a cookie header into a map
func parseCookies(raw string) map[string]string {
	cookies := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "" {
			cookies[name] = value
		}
	}
	return cookies
}

// formatCookies renders a cookie map back into a header value
func formatCookies(cookies map[string]string) string {
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+cookies[name])
	}
	return strings.Join(parts, "; ")
}

// cookieValue returns the value of a named cookie
func cookieValue(raw, name string) string {
	return parseCookies(raw)[name]
}

// mergeResponseCookies adds the cookies of a response to the jar
func mergeResponseCookies(jar map[string]string, resp *http.Response) {
	for _, cookie := range resp.Cookies() {
		if cookie.Name != "" {
			jar[cookie.Name] = cookie.Value
		}
	}
}

// sha1Hash returns the lower case hex SHA1 of s
func sha1Hash(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// pkcs7Pad pads data to a multiple of blockSize
func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(padding)}, padding)...)
}

// pkcs7Unpad removes PKCS7 padding
func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("pkcs7: the data is empty")
	}
	unpadded := int(data[len(data)-1])
	if unpadded == 0 || unpadded > len(data) {
		return nil, errors.New("pkcs7: invalid padding")
	}
	return data[:len(data)-unpadded], nil
}

// aesCbcEncrypt encrypts plaintext with AES CBC
func aesCbcEncrypt(plaintext, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != block.BlockSize() {
		return nil, fmt.Errorf("aesCbcEncrypt: the iv is %d bytes, expected %d", len(iv), block.BlockSize())
	}
	padded := pkcs7Pad(plaintext, block.BlockSize())
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)
	return ciphertext, nil
}

// aesCbcDecrypt decrypts ciphertext with AES CBC
func aesCbcDecrypt(ciphertext, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != block.BlockSize() {
		return nil, fmt.Errorf("aesCbcDecrypt: the iv is %d bytes, expected %d", len(iv), block.BlockSize())
	}
	if len(ciphertext)%block.BlockSize() != 0 {
		return nil, errors.New("aesCbcDecrypt: the ciphertext is not a multiple of the block size")
	}
	decrypted := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(decrypted, ciphertext)
	return pkcs7Unpad(decrypted)
}

// aesEcbDecrypt decrypts ciphertext with AES ECB
func aesEcbDecrypt(ciphertext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	blockSize := block.BlockSize()
	if len(ciphertext)%blockSize != 0 {
		return nil, errors.New("aesEcbDecrypt: the ciphertext is not a multiple of the block size")
	}
	decrypted := make([]byte, len(ciphertext))
	for start := 0; start < len(ciphertext); start += blockSize {
		block.Decrypt(decrypted[start:start+blockSize], ciphertext[start:start+blockSize])
	}
	return pkcs7Unpad(decrypted)
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.Copier          = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ dircache.DirCacher = (*Fs)(nil)
)
