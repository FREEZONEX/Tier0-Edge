package connector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

func validateSMTP(cfg Config) error {
	if !validHost(cfg.Host) || cfg.Port < 1 || cfg.Port > 65535 {
		return errors.New("invalid or restricted SMTP address")
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return errors.New("SMTP authentication requires both username and password")
	}
	for _, address := range append(strings.Split(cfg.To, ","), cfg.From) {
		address = strings.TrimSpace(address)
		parsed, err := mail.ParseAddress(address)
		if err != nil || parsed.Address != address {
			return errors.New("invalid SMTP sender or recipient")
		}
	}
	return nil
}

func sendSMTP(ctx context.Context, cfg Config, title, content string) error {
	if strings.ContainsAny(title, "\r\n") {
		return errors.New("invalid email subject")
	}
	conn, err := dialConnector(ctx, "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		return errors.New("SMTP connection failed")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return errors.New("SMTP connection failed")
	}
	return submitMail(conn, &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}, cfg, title, content)
}

func submitMail(conn net.Conn, tlsConfig *tls.Config, cfg Config, title, content string) error {
	if cfg.Port == 465 {
		conn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return errors.New("SMTP handshake failed")
	}
	defer client.Close()
	if cfg.Port != 465 {
		if ok, _ := client.Extension("STARTTLS"); !ok || client.StartTLS(tlsConfig) != nil {
			return errors.New("SMTP requires a secure TLS connection")
		}
	}
	if cfg.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return errors.New("SMTP authentication failed")
		}
	}
	from := strings.TrimSpace(cfg.From)
	if client.Mail(from) != nil {
		return errors.New("SMTP sender rejected")
	}
	recipients := strings.Split(cfg.To, ",")
	for i, addr := range recipients {
		recipients[i] = strings.TrimSpace(addr)
		if client.Rcpt(recipients[i]) != nil {
			return errors.New("SMTP recipient rejected")
		}
	}
	data, err := client.Data()
	if err != nil || writeMail(data, from, recipients, title, content) != nil || data.Close() != nil {
		return errors.New("SMTP message submission failed")
	}
	// The server already accepted DATA. A lost QUIT response must not trigger a retry.
	_ = client.Quit()
	return nil
}

func writeMail(w io.Writer, from string, recipients []string, title, content string) error {
	// A short template can expand into a long subject. Fold between encoded
	// words only, preserving whitespace and UTF-8 characters on decoding.
	const subjectBytes = 998 - len("Subject: ")
	subject := mime.BEncoding.Encode("UTF-8", title)
	if len(subject) > subjectBytes {
		if subject == title {
			// Plain ASCII is left unencoded by mime, even without word breaks.
			subject = mime.BEncoding.Encode("UTF-8", truncateBytes(title, subjectBytes))
		}
		subject = strings.ReplaceAll(subject, " ", "\r\n ")
	}
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nDate: %s\r\nSubject: %s\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n",
		from, strings.Join(recipients, ",\r\n "), time.Now().Format(time.RFC1123Z), subject); err != nil {
		return err
	}
	body := quotedprintable.NewWriter(w)
	if _, err := io.WriteString(body, content); err != nil {
		return err
	}
	return body.Close()
}
