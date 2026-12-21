package readprofiles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func Keys(p Profile) []string {
	switch p.Auth {
	case "basic":
		return []string{"username", "password"}
	case "custom":
		if p.ID == "openbom" || p.ID == "trello" {
			return []string{"appKey", "token"}
		}
		if p.ID == "duro" {
			return []string{"apiKey"}
		}
		if p.ID == "aws-iot-sitewise" || p.ID == "amazon-s3" || p.ID == "amazon-redshift" {
			return []string{"accessKeyId", "secretAccessKey"}
		}
	}
	return []string{"token"}
}

// SignS3 signs the completed request, including its fixed bucket, range and version.
func SignS3(r *http.Request, region, id, secret string, body ...[]byte) error {
	if (r.Method != http.MethodGet && r.Method != http.MethodPut) || !fluxIdentifier.MatchString(region) || id == "" || secret == "" {
		return errors.New("S3 read credential or region unavailable")
	}
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	digest := emptySHA256
	if r.Method == http.MethodPut {
		if len(body) != 1 {
			return ErrMutation
		}
		sum := sha256.Sum256(body[0])
		digest = hex.EncodeToString(sum[:])
	}
	r.Header.Set("X-Amz-Content-Sha256", digest)
	return v4.NewSigner().SignHTTP(r.Context(), aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, r, digest, "s3", region, time.Now().UTC(), func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
}

// The Data API signs the final JSON body and target header. SQL is generated
// solely from the Source's stored workgroup, database and table.
func SignRedshift(req *http.Request, body []byte, region, id, secret string) error {
	if req.Method != http.MethodPost || !fluxIdentifier.MatchString(region) || id == "" || secret == "" {
		return ErrRead
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	return signAWS(req, body, "redshift-data", region, id, secret)
}
func signAWS(req *http.Request, body []byte, service, region, id, secret string) error {
	if !fluxIdentifier.MatchString(region) || id == "" || secret == "" {
		return ErrRead
	}
	sum := sha256.Sum256(body)
	return v4.NewSigner().SignHTTP(req.Context(), aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, req, hex.EncodeToString(sum[:]), service, region, time.Now().UTC())
}
