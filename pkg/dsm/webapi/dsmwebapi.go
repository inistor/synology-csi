/*
 * Copyright 2021 Synology Inc.
 */

package webapi

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/inistor/synology-csi/pkg/logger"
	log "github.com/sirupsen/logrus"
)

type DSM struct {
	Ip                 string
	Port               int
	Username           string
	Password           string
	Https              bool
	Controller         string
	TLSCACert          string
	TLSServerName      string
	InsecureSkipVerify bool
	SystemInfo

	clientOnce sync.Once
	client     *http.Client
	clientErr  error

	// Every request reads the session id, and a re-login writes it, from
	// concurrent CSI calls.
	sessionMu sync.Mutex
	sid       string
	// loginMu lets one re-login run at a time. A DSM session ends for every
	// request at once, and a login for each one would replace the session
	// the one before it just made.
	loginMu sync.Mutex
}

// session is the session id the DSM's last login returned.
func (dsm *DSM) session() string {
	dsm.sessionMu.Lock()
	defer dsm.sessionMu.Unlock()
	return dsm.sid
}

func (dsm *DSM) setSession(sid string) {
	dsm.sessionMu.Lock()
	defer dsm.sessionMu.Unlock()
	dsm.sid = sid
}

// relogin logs in again unless another request already replaced the
// session that expired.
func (dsm *DSM) relogin(expired string) error {
	dsm.loginMu.Lock()
	defer dsm.loginMu.Unlock()
	if dsm.session() != expired {
		return nil
	}
	return dsm.Login()
}

type SystemInfo struct {
	Hostname      string
	SupportNvmeof bool
	FirmwareVer   string
}

type errData struct {
	Code int `json:"code"`
}

type dsmApiResp struct {
	Success bool    `json:"success"`
	Err     errData `json:"error"`
}

type Response struct {
	StatusCode int
	ErrorCode  int
	Success    bool
	Data       interface{}
}

// Set a timeout on all DSM API requests so that an unresponsive DSM results in failing
// (retryable) requests instead of hanging goroutines indefinitely.
const requestTimeout = 60 * time.Second

func (dsm *DSM) newHTTPClient() (*http.Client, error) {
	if !dsm.Https {
		return &http.Client{Timeout: requestTimeout}, nil
	}

	tlsCfg := &tls.Config{}

	if dsm.TLSServerName != "" {
		tlsCfg.ServerName = dsm.TLSServerName
	}

	if dsm.InsecureSkipVerify {
		if dsm.TLSCACert != "" {
			log.Warnf("tlsCACert is configured but will be ignored for DSM %s because insecureSkipVerify is true.", dsm.Ip)
		}
		log.Warnf("TLS certificate verification is disabled for DSM %s. "+
			"This is insecure; provide tlsCACert instead.", dsm.Ip)
		tlsCfg.InsecureSkipVerify = true
	} else if dsm.TLSCACert != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			log.Warnf("Failed to load system CA pool for DSM %s, falling back to empty pool: %v", dsm.Ip, err)
			pool = x509.NewCertPool()
		}
		if ok := pool.AppendCertsFromPEM([]byte(dsm.TLSCACert)); !ok {
			return nil, fmt.Errorf("failed to parse TLS CA certificate for DSM %s", dsm.Ip)
		}
		tlsCfg.RootCAs = pool
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg

	return &http.Client{Transport: tr, Timeout: requestTimeout}, nil
}

// httpClient returns one client per DSM, so its connection pool outlives a single request.
func (dsm *DSM) httpClient() (*http.Client, error) {
	dsm.clientOnce.Do(func() {
		dsm.client, dsm.clientErr = dsm.newHTTPClient()
	})
	return dsm.client, dsm.clientErr
}

func (dsm *DSM) sendRequest(apiTemplate interface{}, params url.Values, cgiPath string) (Response, error) {
	sid := dsm.session()
	resp, err := dsm.send(sid, apiTemplate, params, cgiPath)
	if err != nil && (resp.ErrorCode == 105 || resp.ErrorCode == 106 || resp.ErrorCode == 119) { // 105: WEBAPI_ERR_NO_PERMISSION, 106: session timeout, 119: WEBAPI_ERR_SID_NOT_FOUND
		// Re-login
		if err := dsm.relogin(sid); err != nil {
			return Response{}, fmt.Errorf("Failed to re-login to DSM: [%s]. err: %v", dsm.Ip, err)
		}
		log.Info("Re-login succeeded.")
		return dsm.send(dsm.session(), apiTemplate, params, cgiPath)
	}

	return resp, err
}

func (dsm *DSM) sendRequestWithoutConnectionCheck(apiTemplate interface{}, params url.Values, cgiPath string) (Response, error) {
	return dsm.send(dsm.session(), apiTemplate, params, cgiPath)
}

// send makes one request on the session sid.
func (dsm *DSM) send(sid string, apiTemplate interface{}, params url.Values, cgiPath string) (Response, error) {
	client, err := dsm.httpClient()
	if err != nil {
		return Response{}, err
	}

	var req *http.Request
	var cgiUrl string

	// Ex: http://10.12.12.14:5000/webapi/auth.cgi
	if dsm.Https {
		cgiUrl = fmt.Sprintf("https://%s:%d/%s", dsm.Ip, dsm.Port, cgiPath)
	} else {
		cgiUrl = fmt.Sprintf("http://%s:%d/%s", dsm.Ip, dsm.Port, cgiPath)
	}

	// Parameters go in a POST body, never the URL: they include the login
	// password, and URLs end up in web server and proxy logs.
	body := params.Encode()

	if logger.WebapiDebug {
		log.Debugln(redactedParams(params))
	}

	req, err = http.NewRequest(http.MethodPost, cgiUrl, strings.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if sid != "" {
		cookie := http.Cookie{Name: "id", Value: sid}
		req.AddCookie(&cookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer func() {
		// DSM sends the terminating chunk after the JSON; closing before it arrives discards the connection.
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	// For debug print text body
	var bodyText []byte
	if logger.WebapiDebug {
		bodyText, err = io.ReadAll(resp.Body)
		if err != nil {
			return Response{}, err
		}
		s := string(bodyText)
		log.Debugln(s)
	}

	if resp.StatusCode != 200 && resp.StatusCode != 302 {
		return Response{}, fmt.Errorf("Bad response status code: %d", resp.StatusCode)
	}

	// Strip data json data from response
	type envelop struct {
		dsmApiResp
		Data json.RawMessage `json:"data"`
	}

	e := envelop{}
	var outResp Response

	if logger.WebapiDebug {
		if err := json.Unmarshal(bodyText, &e); err != nil {
			return Response{}, err
		}
	} else {
		decoder := json.NewDecoder(resp.Body)

		if err := decoder.Decode(&e); err != nil {
			return Response{}, err
		}
	}
	outResp.Success = e.Success
	outResp.ErrorCode = e.Err.Code
	outResp.StatusCode = resp.StatusCode

	if !e.Success {
		return outResp, fmt.Errorf("DSM Api error. Error code:%d", outResp.ErrorCode)
	}

	if e.Data != nil {
		if err := json.Unmarshal(e.Data, apiTemplate); err != nil {
			return Response{}, err
		}
	}

	outResp.Data = apiTemplate

	if err != nil {
		return Response{}, err
	}

	return outResp, nil
}

// Login by given user name and password
func (dsm *DSM) Login() error {
	params := url.Values{}
	params.Add("api", "SYNO.API.Auth")
	params.Add("method", "login")
	params.Add("version", "3")
	params.Add("account", dsm.Username)
	params.Add("passwd", dsm.Password)
	params.Add("format", "sid")

	type LoginResp struct {
		Sid string `json:"sid"`
	}

	resp, err := dsm.sendRequestWithoutConnectionCheck(&LoginResp{}, params, "webapi/auth.cgi")
	if err != nil {
		r, _ := regexp.Compile("passwd=.*&")
		temp := r.ReplaceAllString(err.Error(), "")

		return fmt.Errorf("%s", temp)
	}

	loginResp, ok := resp.Data.(*LoginResp)
	if !ok {
		return fmt.Errorf("Failed to assert response to %T", &LoginResp{})
	}
	dsm.setSession(loginResp.Sid)

	return nil
}

// Logout on current IP and reset the synoToken
func (dsm *DSM) Logout() error {
	params := url.Values{}
	params.Add("api", "SYNO.API.Auth")
	params.Add("method", "logout")
	params.Add("version", "1")

	_, err := dsm.sendRequestWithoutConnectionCheck(&struct{}{}, params, "webapi/entry.cgi")
	if err != nil {
		return err
	}
	dsm.setSession("")

	return nil
}

// redactedParams encodes request parameters for a debug log, with secrets hidden.
func redactedParams(params url.Values) string {
	redacted := url.Values{}
	for key, values := range params {
		switch key {
		case "passwd", "password", "mutual_password", "_sid":
			redacted[key] = []string{"REDACTED"}
		default:
			redacted[key] = values
		}
	}
	return redacted.Encode()
}
