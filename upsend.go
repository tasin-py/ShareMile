package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Sending files back to the sharer from the app (the browser page has its own
// upload box). The sharer can turn this on or off at any time; both the app
// and the browser page ask /s/<token>/up whether it is allowed.

type upSend struct {
	Files int    `json:"files"`
	Sent  int64  `json:"sent"`
	Total int64  `json:"total"`
	State string `json:"state"` // sending|done|error
	Err   string `json:"err,omitempty"`
}

var (
	upMu    sync.Mutex
	upSends = map[string]*upSend{} // token -> latest send
)

// senderBase finds the sharer's current address for a token.
func senderBase(token string) (string, error) {
	recvMu.Lock()
	defer recvMu.Unlock()
	if m := recvCache[token]; m != nil {
		return m.Base, nil
	}
	for _, t := range recvTasks {
		if t.Token == token {
			return t.Base, nil
		}
	}
	return "", errors.New("open the link again first")
}

// recvUpState says whether the sharer currently accepts files, plus the progress of
// the latest send to them.
func recvUpState(token string) (map[string]any, error) {
	base, err := senderBase(token)
	if err != nil {
		return nil, err
	}
	on := false
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/s/"+token+"/up", nil)
	if resp, err := recvClient.Do(req); err == nil {
		var v struct {
			On bool `json:"on"`
		}
		if resp.StatusCode == 200 && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&v) == nil {
			on = v.On
		}
		resp.Body.Close()
	}
	upMu.Lock()
	defer upMu.Unlock()
	var s *upSend
	if u := upSends[token]; u != nil {
		c := *u
		s = &c
	}
	return map[string]any{"on": on, "send": s}, nil
}

type progressReader struct {
	r io.Reader
	u *upSend
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	upMu.Lock()
	p.u.Sent += int64(n)
	upMu.Unlock()
	return n, err
}

// recvSend uploads files to the sharer in the background.
func recvSend(token string, paths []string) (int, error) {
	base, err := senderBase(token)
	if err != nil {
		return 0, err
	}
	if st, _ := recvUpState(token); st == nil || st["on"] != true {
		return 0, errors.New("the sender hasn't allowed files to be sent back. Ask them to tick \"Let receivers send files back to me\"")
	}
	if len(paths) == 0 {
		if paths, err = pickPaths(false, "Choose files to send"); err != nil || len(paths) == 0 {
			return 0, err
		}
	}
	var files []string
	var total int64
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			files = append(files, p)
			total += fi.Size()
		}
	}
	if len(files) == 0 {
		return 0, errors.New("pick one or more files (folders can't be sent back)")
	}
	upMu.Lock()
	if u := upSends[token]; u != nil && u.State == "sending" {
		upMu.Unlock()
		return 0, errors.New("still sending the last files. Wait for them to finish")
	}
	u := &upSend{Files: len(files), Total: total, State: "sending"}
	upSends[token] = u
	upMu.Unlock()

	go func() {
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			for _, p := range files {
				f, err := os.Open(p)
				if err != nil {
					pw.CloseWithError(err)
					return
				}
				part, err := mw.CreateFormFile("f", filepath.Base(p))
				if err == nil {
					_, err = io.Copy(part, progressReader{f, u})
				}
				f.Close()
				if err != nil {
					pw.CloseWithError(err)
					return
				}
			}
			pw.CloseWithError(mw.Close())
		}()
		req, _ := http.NewRequest("POST", base+"/s/"+token+"/up", pr)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		setNameHeader(req)
		// No overall timeout: big files take as long as they take. The transport's
		// header timeout still catches a sender that went away.
		resp, err := recvClient.Do(req)
		msg := ""
		switch {
		case err != nil:
			msg = "the connection to the sender was lost"
		case resp.StatusCode == http.StatusForbidden:
			msg = "the sender turned off sending files back"
		case resp.StatusCode != 200:
			msg = "the sender answered with " + resp.Status
		}
		if resp != nil {
			resp.Body.Close()
		}
		pr.Close()
		upMu.Lock()
		if msg != "" {
			u.State, u.Err = "error", msg
		} else {
			u.State, u.Sent = "done", u.Total
		}
		upMu.Unlock()
	}()
	return len(files), nil
}
