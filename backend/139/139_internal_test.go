package yun139

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/139/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeURIComponent(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{`{"a":"b"}`, `%7B%22a%22%3A%22b%22%7D`},
		{`a b`, `a%20b`}, // spaces become %20, as in JavaScript
		{`a+b`, `a%2Bb`}, // a literal plus is percent encoded
		{`!'()*`, `!'()*`},
		{`~`, `~`},
	} {
		assert.Equal(t, test.want, encodeURIComponent(test.in), test.in)
	}
}

func TestCalSign(t *testing.T) {
	const body = `{"parentFileId":"/","name":"test"}`
	const ts = "2026-01-02 03:04:05"
	sign := calSign(body, ts, "0123456789abcdef")

	// The sign is an upper case hex MD5
	assert.Len(t, sign, 32)
	assert.Equal(t, strings.ToUpper(sign), sign)
	_, err := hex.DecodeString(sign)
	assert.NoError(t, err)

	// It must be stable and depend on all of the inputs
	assert.Equal(t, sign, calSign(body, ts, "0123456789abcdef"))
	assert.NotEqual(t, sign, calSign(body+" ", ts, "0123456789abcdef"))
	assert.NotEqual(t, sign, calSign(body, ts+" ", "0123456789abcdef"))
	assert.NotEqual(t, sign, calSign(body, ts, "0123456789abcdee"))
}

func TestParseAuthorization(t *testing.T) {
	expiry := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	token := "deadbeef|f|0|" + strconv.FormatInt(expiry.UnixMilli(), 10)
	auth := base64.StdEncoding.EncodeToString([]byte("pc:13800138000:" + token))

	account, gotToken, gotExpiry, err := parseAuthorization(auth)
	require.NoError(t, err)
	assert.Equal(t, "13800138000", account)
	assert.Equal(t, token, gotToken)
	assert.True(t, expiry.Equal(gotExpiry), "got %v want %v", gotExpiry, expiry)

	for _, bad := range []string{
		"not base64!!",
		base64.StdEncoding.EncodeToString([]byte("pc:account")),
		base64.StdEncoding.EncodeToString([]byte("pc:account:a|b")),
		base64.StdEncoding.EncodeToString([]byte("pc:account:a|b|c|notanumber")),
	} {
		_, _, _, err := parseAuthorization(bad)
		assert.Error(t, err, bad)
	}
}

func TestMakePartInfos(t *testing.T) {
	for _, test := range []struct {
		size     int64
		partSize int64
		want     []int64
	}{
		{0, 100, []int64{0}},
		{100, 100, []int64{100}},
		{101, 100, []int64{100, 1}},
		{250, 100, []int64{100, 100, 50}},
	} {
		partInfos := makePartInfos(test.size, test.partSize)
		require.Len(t, partInfos, len(test.want), "size %d", test.size)
		var covered, offset int64
		for i, part := range partInfos {
			assert.EqualValues(t, i+1, part.PartNumber)
			assert.Equal(t, test.want[i], part.PartSize, "part %d of size %d", i, test.size)
			assert.Equal(t, offset, part.ParallelHashCtx.PartOffset, "part %d of size %d", i, test.size)
			offset += part.PartSize
			covered += part.PartSize
		}
		assert.Equal(t, test.size, covered, "parts must cover the whole file")
	}
}

func TestPartSize(t *testing.T) {
	f := &Fs{}
	assert.Equal(t, int64(defaultPartSize), f.partSize(0))
	assert.Equal(t, int64(defaultPartSize), f.partSize(int64(largeFileCutoff)))
	assert.Equal(t, int64(largePartSize), f.partSize(int64(largeFileCutoff)+1))
	f.opt.PartSize = 5 * 1024 * 1024
	assert.Equal(t, int64(5*1024*1024), f.partSize(0))
	assert.Equal(t, int64(5*1024*1024), f.partSize(int64(largeFileCutoff)+1))
}

func TestCookies(t *testing.T) {
	raw := "Os_SSo_Sid=abc; RMKEY=def; ; broken"
	jar := parseCookies(raw)
	assert.Equal(t, map[string]string{"Os_SSo_Sid": "abc", "RMKEY": "def"}, jar)
	assert.Equal(t, "Os_SSo_Sid=abc; RMKEY=def", formatCookies(jar))
	assert.Equal(t, "abc", cookieValue(raw, "Os_SSo_Sid"))
	assert.Equal(t, "", cookieValue(raw, "missing"))
}

func TestParsePersonalTime(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, in := range []string{
		"2026-01-02T03:04:05.123+00:00",
		"2026-01-02T03:04:05+00:00",
		"2026-01-02T03:04:05Z",
	} {
		assert.Equal(t, want.Unix(), parsePersonalTime(in).Unix(), in)
	}
	assert.True(t, parsePersonalTime("").IsZero())
	// Unparsable times are reported as the zero time rather than panicking
	assert.True(t, parsePersonalTime("nonsense").IsZero())
}

func TestJSONValue(t *testing.T) {
	data := []byte(`{"var":{"artifact":"secret"},"code":"42"}`)
	assert.Equal(t, "secret", jsonValue(data, "var", "artifact"))
	assert.Equal(t, "42", jsonValue(data, "code"))
	assert.Equal(t, "", jsonValue(data, "var", "missing"))
	assert.Equal(t, "", jsonValue(data, "missing"))
	assert.Equal(t, "", jsonValue([]byte("not json"), "code"))
}

func TestErrFromMessage(t *testing.T) {
	assert.Equal(t, fs.ErrorObjectNotFound, errFromMessage("123", "the file does not exist"))
	assert.Equal(t, fs.ErrorObjectNotFound, errFromMessage("123", "文件不存在"))
	assert.Equal(t, fs.ErrorPermissionDenied, errFromMessage("123", "permission denied"))
	assert.Equal(t, fs.ErrorDirExists, errFromMessage("123", "already exists"))
	err := errFromMessage("999", "something went wrong")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "something went wrong")
	assert.Contains(t, err.Error(), "999")
}

func TestSpoolToTempFile(t *testing.T) {
	content := []byte("hello 139")
	tmp, size, sum, err := spoolToTempFile(context.Background(), bytes.NewReader(content))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, tmp.Close())
		require.NoError(t, os.Remove(tmp.Name()))
	}()

	assert.EqualValues(t, len(content), size)
	want := sha256.Sum256(content)
	assert.Equal(t, hex.EncodeToString(want[:]), sum)

	// The file is rewound ready to be read again
	got := make([]byte, len(content))
	n, err := tmp.Read(got)
	require.NoError(t, err)
	assert.Equal(t, content, got[:n])
}

func TestAesCbcRoundTrip(t *testing.T) {
	key, err := hex.DecodeString(keyHex1)
	require.NoError(t, err)
	iv := bytes.Repeat([]byte{0x42}, aes.BlockSize)
	plaintext := []byte(`{"loginMode":"0"}`)

	ciphertext, err := aesCbcEncrypt(plaintext, key, iv)
	require.NoError(t, err)
	require.Zero(t, len(ciphertext)%aes.BlockSize)

	got, err := aesCbcDecrypt(ciphertext, key, iv)
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)

	// A bad length must be rejected rather than panicking
	_, err = aesCbcDecrypt(ciphertext[:len(ciphertext)-1], key, iv)
	assert.Error(t, err)
	_, err = aesCbcEncrypt(plaintext, key, iv[:aes.BlockSize-1])
	assert.Error(t, err)
}

func TestAesEcbDecrypt(t *testing.T) {
	key, err := hex.DecodeString(keyHex2)
	require.NoError(t, err)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	plaintext := []byte(`{"authToken":"tok","account":"13800138000"}`)
	padded := pkcs7Pad(plaintext, block.BlockSize())
	ciphertext := make([]byte, len(padded))
	for start := 0; start < len(padded); start += block.BlockSize() {
		block.Encrypt(ciphertext[start:start+block.BlockSize()], padded[start:start+block.BlockSize()])
	}

	got, err := aesEcbDecrypt(ciphertext, key)
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)

	_, err = aesEcbDecrypt(ciphertext[:len(ciphertext)-1], key)
	assert.Error(t, err)

	_, err = pkcs7Unpad(nil)
	assert.Error(t, err)
	_, err = pkcs7Unpad([]byte{0x00})
	assert.Error(t, err)
}

func TestObjectInterface(t *testing.T) {
	o := &Object{fs: &Fs{}, remote: "dir/file.txt", size: 42}
	assert.Equal(t, "dir/file.txt", o.Remote())
	assert.Equal(t, "dir/file.txt", o.String())
	assert.EqualValues(t, 42, o.Size())
	assert.True(t, o.Storable())
	assert.Equal(t, fs.ErrorCantSetModTime, o.SetModTime(context.Background(), time.Now()))
}

func TestPrecisionAndHashes(t *testing.T) {
	f := &Fs{}
	assert.Equal(t, fs.ModTimeNotSupported, f.Precision())
	// The checksums come free with the listing so SHA256 is always supported
	assert.Equal(t, hash.NewHashSet(hash.SHA256), f.Hashes())
}

func TestHash(t *testing.T) {
	o := &Object{fs: &Fs{}, remote: "file.txt", size: 1, hash: "cafe"}

	sum, err := o.Hash(context.Background(), hash.SHA256)
	require.NoError(t, err)
	assert.Equal(t, "cafe", sum)

	// Only SHA256 is supported
	for _, ty := range []hash.Type{hash.MD5, hash.SHA1} {
		_, err := o.Hash(context.Background(), ty)
		assert.Equal(t, hash.ErrUnsupported, err, ty.String())
	}

	// A file the server hasn't hashed reports no hash rather than an error so
	// that it is compared by size
	o.hash = ""
	sum, err = o.Hash(context.Background(), hash.SHA256)
	require.NoError(t, err)
	assert.Equal(t, "", sum)
}

func TestFileHash(t *testing.T) {
	assert.Equal(t, "abc", fileHash(&api.FileItem{ContentHash: "abc", ContentHashAlgorithm: "sha256"}))
	assert.Equal(t, "abc", fileHash(&api.FileItem{ContentHash: "abc", ContentHashAlgorithm: "SHA256"}))
	// Folders and files the server hasn't hashed have no checksum
	assert.Equal(t, "", fileHash(&api.FileItem{ContentHashAlgorithm: "sha256"}))
	assert.Equal(t, "", fileHash(&api.FileItem{}))
	// A checksum made with another algorithm must not be mistaken for SHA256
	assert.Equal(t, "", fileHash(&api.FileItem{ContentHash: "abc", ContentHashAlgorithm: "md5"}))
}

// listResponse is a real /file/list response
const listResponse = `{
	"success": true,
	"code": "0000",
	"message": "请求成功",
	"data": {
		"items": [
			{
				"fileId": "/synbox",
				"parentFileId": "/",
				"name": "同步盘",
				"description": null,
				"type": "folder",
				"fileExtension": "",
				"category": "folder",
				"createdAt": "2023-10-24T15:48:09.000+08:00",
				"updatedAt": "2023-12-22T23:09:14.000+08:00",
				"trashedAt": null,
				"size": null,
				"thumbnailUrls": null,
				"contentHash": null,
				"contentHashAlgorithm": null,
				"systemDir": true,
				"revisionId": null
			},
			{
				"fileId": "DFkaF9K4AFoA1011WIa2H0lC04020240412102130oa4",
				"parentFileId": "/",
				"name": "proxypin-scripts.json",
				"description": null,
				"type": "file",
				"fileExtension": "json",
				"category": "others",
				"createdAt": "2024-04-12T10:21:30.000+08:00",
				"updatedAt": "2024-04-12T10:21:31.000+08:00",
				"trashedAt": null,
				"size": 786,
				"thumbnailUrls": null,
				"contentHash": "c748fb7b7655ad4ff4b46a8a1c6e26992455518a24c43707ce201f25926d4760",
				"contentHashAlgorithm": "sha256",
				"systemDir": false,
				"revisionId": "A1011WIa2H0lC04020240412102130oa4.02130oa41"
			}
		],
		"nextPageCursor": null
	}
}`

func TestListResponseParsing(t *testing.T) {
	var resp api.ListResp
	require.NoError(t, json.Unmarshal([]byte(listResponse), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, "0000", resp.Code)
	require.Len(t, resp.Data.Items, 2)
	// A null cursor means the listing is complete
	assert.Equal(t, "", resp.Data.NextPageCursor)

	folder := resp.Data.Items[0]
	assert.True(t, folder.IsDir())
	assert.Equal(t, "/synbox", folder.FileId)
	assert.Equal(t, "同步盘", folder.Name)
	// The size of a folder is null in the JSON
	assert.EqualValues(t, 0, folder.Size)
	assert.Equal(t, "", fileHash(&folder))

	file := resp.Data.Items[1]
	assert.False(t, file.IsDir())
	assert.EqualValues(t, 786, file.Size)
	assert.Equal(t, "c748fb7b7655ad4ff4b46a8a1c6e26992455518a24c43707ce201f25926d4760", fileHash(&file))

	// Timestamps are returned with a numeric offset and milliseconds
	want := time.Date(2024, 4, 12, 10, 21, 31, 0, time.FixedZone("", 8*60*60))
	assert.True(t, want.Equal(parsePersonalTime(file.UpdatedAt)), "got %v", parsePersonalTime(file.UpdatedAt))
}
