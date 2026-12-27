package api

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/credentials/pb"
	"github.com/Rocket-Rescue-Node/rescue-api/services"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type response struct {
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type decodingError struct {
	status int
	msg    string
}

func (br *decodingError) Error() string {
	return br.msg
}

type CreateCredentialRequest struct {
	Address common.Address `json:"address"`
	Msg     []byte         `json:"msg"`
	Sig     []byte         `json:"sig"`
	Version string         `json:"version"`

	operatorType credentials.OperatorType `json:"-"`
}

func (c *CreateCredentialRequest) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("request body must be a JSON object")
	}

	var aux struct {
		Address string `json:"address"`
		Msg     string `json:"msg"`
		Sig     string `json:"sig"`
		Version string `json:"version"`
	}
	if err := jsonv2.Unmarshal(trimmed, &aux, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}

	if !common.IsHexAddress(aux.Address) {
		return errors.New("invalid address hex")
	}
	c.Address = common.HexToAddress(aux.Address)
	c.Msg = []byte(aux.Msg)
	c.Version = aux.Version

	var err error
	c.Sig, err = hexutil.Decode(aux.Sig)
	if err != nil {
		return fmt.Errorf("invalid signature hex: %w", err)
	}

	return nil
}

type CreateCredentialResponse struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	Timestamp int64  `json:"timestamp"`
	ExpiresAt int64  `json:"expiresAt"`
}

type OperatorInfoRequest CreateCredentialRequest

type OperatorInfoResponse struct {
	CredentialEvents []int64          `json:"credentialEvents"`
	QuotaSettings    *json.RawMessage `json:"quotaSettings"`
}

type LifetimeStatsByType struct {
	Rocketpool int64 `json:"rocketpool"`
	Solo       int64 `json:"solo"`
}

type PeriodUsage struct {
	AccessGranted int64 `json:"accessGranted"`
	Users         int64 `json:"users"`
}

type PeriodStats struct {
	Week  PeriodUsage `json:"week"`
	Month PeriodUsage `json:"month"`
	Year  PeriodUsage `json:"year"`
}

type LifetimeStatsResponse struct {
	AccessGranted LifetimeStatsByType `json:"accessGranted"`
	Users         LifetimeStatsByType `json:"users"`
	Periods       PeriodStats         `json:"periods"`
}

func validateJSONRequest(r *http.Request, req *CreateCredentialRequest) error {
	if req == nil {
		return &decodingError{status: http.StatusBadRequest, msg: "invalid request"}
	}

	contentType := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		const msg = "Content-Type is not application/json"
		return &decodingError{status: http.StatusUnsupportedMediaType, msg: msg}
	}

	if err := jsonv2.UnmarshalRead(r.Body, req); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return &decodingError{status: http.StatusRequestEntityTooLarge, msg: "request body too large"}
		}
		const msg = "invalid or multiple JSON objects in request body"
		return &decodingError{status: http.StatusBadRequest, msg: msg}
	}

	// Check querystring for operator_type
	operatorType, ok := r.URL.Query()["operator_type"]
	if ok && len(operatorType) > 0 && strings.EqualFold(operatorType[0], "solo") {
		req.operatorType = pb.OperatorType_OT_SOLO
	}

	return nil
}

func writeJSONResponse(w http.ResponseWriter, code int, data any, err string) error {
	resp, merr := json.Marshal(response{Data: data, Error: err})
	if merr != nil {
		return merr
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, e := w.Write(resp)
	return e
}

func writeJSONError(w http.ResponseWriter, err error) error {
	if de, ok := errors.AsType[*decodingError](err); ok {
		return writeJSONResponse(w, de.status, nil, de.msg)
	}
	switch {
	case errors.Is(err, &services.ValidationError{}):
		return writeJSONResponse(w, http.StatusBadRequest, nil, err.Error())
	case errors.Is(err, &services.AuthenticationError{}):
		return writeJSONResponse(w, http.StatusUnauthorized, nil, err.Error())
	case errors.Is(err, &services.AuthorizationError{}):
		return writeJSONResponse(w, http.StatusForbidden, nil, err.Error())
	default:
		return writeJSONResponse(w, http.StatusInternalServerError, nil, "internal server error")
	}
}
