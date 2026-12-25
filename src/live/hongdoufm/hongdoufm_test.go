package hongdoufm

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/live"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestLive(t *testing.T, rawURL string, rt roundTripFunc) *Live {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	built, err := (&builder{}).Build(parsed)
	require.NoError(t, err)
	l := built.(*Live)
	l.RequestSession = requests.NewSession(&http.Client{Transport: rt})
	return l
}

func encryptForTest(t *testing.T, plain string) string {
	t.Helper()
	block, err := aes.NewCipher([]byte(secretkey))
	require.NoError(t, err)
	padLen := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append([]byte(plain), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(encrypted, padded)
	return base64.StdEncoding.EncodeToString(encrypted)
}

func TestInvalidRoomURLsDoNotPanic(t *testing.T) {
	cases := []string{
		"https://www.hongdoufm.com",
		"https://www.hongdoufm.com/",
		"https://www.hongdoufm.com/room",
		"https://www.hongdoufm.com/123456",
		"https://www.hongdoufm.com/room/",
		"https://www.hongdoufm.com//123456",
		"https://www.hongdoufm.com/PcLive/index/detail?",
		"https://www.hongdoufm.com/PcLive/index/detail?foo=bar",
		"https://www.hongdoufm.com/PcLive/index/detail?id=",
		"https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=12345678",
		"https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=***notbase64***",
		"https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=%ZZ",
		"https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=%25ZZ",
		"https://www.hongdoufm.com/PcLive/index/detail?id=12345&_specific_parameter=%ZZ",
		"https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=" + url.QueryEscape(encryptForTest(t, "id=%ZZ")),
	}

	for _, rawURL := range cases {
		t.Run(rawURL, func(t *testing.T) {
			l := newTestLive(t, rawURL, func(req *http.Request) (*http.Response, error) {
				t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
				return nil, nil
			})

			info, err := l.GetInfo()
			require.Nil(t, info)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)

			urls, err := l.GetStreamUrls()
			require.Nil(t, urls)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
		})
	}
}

func TestDecryptAndPaddingSafety(t *testing.T) {
	t.Run("合法密文正常解密", func(t *testing.T) {
		cipherText := encryptForTest(t, "2081356094101258743?sign=abc")
		plain, err := decrypt(cipherText)
		require.NoError(t, err)
		require.Equal(t, "2081356094101258743?sign=abc", plain)
	})

	t.Run("非块长对齐的合法Base64不panic", func(t *testing.T) {
		// "12345678" 是合法 base64（解码后 6 字节），修复前会在 CryptBlocks 触发 panic。
		_, err := decrypt("12345678")
		require.Error(t, err)
	})

	t.Run("空密文不panic", func(t *testing.T) {
		_, err := decrypt("")
		require.Error(t, err)
	})

	t.Run("无效PKCS7填充不panic", func(t *testing.T) {
		_, err := pkcs7Unpadding(nil)
		require.Error(t, err)

		zeroPad := make([]byte, aes.BlockSize)
		_, err = pkcs7Unpadding(zeroPad)
		require.Error(t, err)

		overflowPad := bytes.Repeat([]byte{0x20}, aes.BlockSize)
		_, err = pkcs7Unpadding(overflowPad)
		require.Error(t, err)

		mismatchPad := bytes.Repeat([]byte{0x01}, aes.BlockSize)
		mismatchPad[aes.BlockSize-1] = 0x04
		_, err = pkcs7Unpadding(mismatchPad)
		require.Error(t, err)
	})
}

func TestPlainBase64LikeRoomIDFallsBackSafely(t *testing.T) {
	var requestedURL string
	l := newTestLive(t, "https://www.hongdoufm.com/room/12345678", func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"h":{"code":200},"b":{"userInfo":{"nickname":"主播A"},"title":"标题A","status":4}}`)),
		}, nil
	})

	info, err := l.GetInfo()
	require.NoError(t, err)
	require.Equal(t, roomInitUrl+"12345678", requestedURL)
	require.Equal(t, "主播A", info.HostName)
	require.Equal(t, "标题A", info.RoomName)
	require.True(t, info.Status)
}

func TestSpecificParameterAndConcurrentCalls(t *testing.T) {
	// 覆盖注释中真实 URL-safe Base64 样本与标准 Base64（含 '+'）两种形态。
	for _, tc := range []struct {
		name   string
		rawURL string
	}{
		{
			name:   "URL安全Base64真实样本",
			rawURL: "https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=W3-Fy88x1VpVp8SIOS_9_Jwt52fAj7OCm07pIritnjzILTCoJjkQLLp7zsPU60cJtrzVgdwx66LiAu0-7IggJQ%3D%3D",
		},
		{
			name:   "标准Base64经QueryEscape",
			rawURL: "https://www.hongdoufm.com/PcLive/index/detail?_specific_parameter=" + url.QueryEscape(encryptForTest(t, "id=2081356094101258743&sign=test")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLive(t, tc.rawURL, func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, roomInitUrl+"2081356094101258743", req.URL.String())
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"h":{"code":200},"b":{"userInfo":{"nickname":"加密主播"},"title":"标题B","status":4,"flvPlayUrl":"https://cdn.example/live.flv"}}`)),
				}, nil
			})

			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(2)
				go func() {
					defer wg.Done()
					info, err := l.GetInfo()
					if !assert.NoError(t, err) || !assert.NotNil(t, info) {
						return
					}
					assert.Equal(t, "hongdoufm/2081356094101258743", info.CustomLiveId)
				}()
				go func() {
					defer wg.Done()
					urls, err := l.GetStreamUrls()
					if !assert.NoError(t, err) {
						return
					}
					assert.Len(t, urls, 1)
				}()
			}
			wg.Wait()
		})
	}
}
