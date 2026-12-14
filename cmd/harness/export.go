package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"time"
)

// exportCmd downloads a zip of everything the signed-in user owns. It never
// overwrites a file.
func exportCmd(cl *client, args []string) error {
	if len(args) > 1 {
		return errors.New("usage: harness export [FILE.zip]")
	}
	local := "harness-export-" + time.Now().UTC().Format("2006-01-02") + ".zip"
	if len(args) == 1 {
		local = args[0]
	}
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	resp, err := cl.raw("GET", "/v1/me/export", "", nil)
	if err != nil {
		f.Close()
		os.Remove(local)
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(local)
		return fmt.Errorf("export interrupted: %w", err)
	}
	fmt.Printf("saved your data to %s (%d bytes)\n", local, n)
	return nil
}

// userDeleteCmd schedules an account for deletion (admins).
func userDeleteCmd(cl *client, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: harness user-delete USER_ID")
	}
	var u struct {
		Email       string
		DeleteAfter time.Time `json:"delete_after"`
	}
	if err := cl.do("DELETE", "/v1/admin/users/"+url.PathEscape(args[0]), nil, &u); err != nil {
		return err
	}
	fmt.Printf("%s is disabled and will be deleted on %s unless restored\n", safeTerm(u.Email), u.DeleteAfter.Local().Format("2006-01-02 15:04"))
	return nil
}

// userRestoreCmd cancels a scheduled deletion (admins).
func userRestoreCmd(cl *client, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: harness user-restore USER_ID")
	}
	var u struct{ Email string }
	if err := cl.do("POST", "/v1/admin/users/"+url.PathEscape(args[0])+"/restore", nil, &u); err != nil {
		return err
	}
	fmt.Printf("%s is restored and enabled\n", safeTerm(u.Email))
	return nil
}
