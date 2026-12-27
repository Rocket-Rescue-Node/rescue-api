package api

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Rocket-Rescue-Node/rescue-api/services"
	"github.com/rs/cors"
	"go.uber.org/zap"
)

type apiRouter struct {
	svc    *services.Service
	logger *zap.Logger
}

func (ar *apiRouter) readJSONRequest(r *http.Request) (*signedRequest, error) {
	out := new(signedRequest)

	// Validate the request body
	if err := validateJSONRequest(r, out); err != nil {
		return nil, err
	}

	sigHash := sha256.Sum256(out.Sig)
	ar.logger.Info("Decoded request",
		zap.String("method", r.Method),
		zap.String("endpoint", r.URL.Path),
		zap.String("address", out.Address.Hex()),
		zap.String("msg", string(out.Msg)),
		zap.String("sig_sha256", hex.EncodeToString(sigHash[:8])),
		zap.String("version", out.Version),
		zap.Int("operator_type", int(out.operatorType)),
	)

	return out, nil
}

func (ar *apiRouter) jsonHandler(h func(*http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, data, err := h(r)
		var errMsg string
		if err != nil {
			status, errMsg = errorResponse(err)
			if status == http.StatusInternalServerError {
				ar.logger.Error("Internal server error",
					zap.String("method", r.Method),
					zap.String("endpoint", r.URL.Path),
					zap.Error(err),
				)
			}
			data = nil
		}
		if werr := writeJSONResponse(w, status, data, errMsg); werr != nil {
			ar.logger.Error("Error writing response", zap.Error(werr))
		}
	}
}

func (ar *apiRouter) CreateCredential(r *http.Request) (int, any, error) {
	req, err := ar.readJSONRequest(r)
	if err != nil {
		return 0, nil, err
	}

	cred, err := ar.svc.CreateCredentialWithRetry(r.Context(), req.Msg, req.Sig, req.Address, req.operatorType)
	if err != nil {
		return 0, nil, err
	}

	ar.logger.Info("Created credential",
		zap.String("nodeID", hex.EncodeToString(cred.Credential.NodeId)),
		zap.Int("operator_type", int(cred.Credential.OperatorType)),
		zap.Int64("timestamp", cred.Credential.Timestamp))

	password, err := cred.Base64URLEncodePassword()
	if err != nil {
		return 0, nil, err
	}

	expires := time.Unix(cred.Credential.Timestamp, 0).Add(services.AuthValidityWindow(cred.Credential.OperatorType))

	resp := CreateCredentialResponse{
		Username:  cred.Base64URLEncodeUsername(),
		Password:  password,
		Timestamp: cred.Credential.Timestamp,
		ExpiresAt: expires.Unix(),
	}

	return http.StatusCreated, resp, nil
}

func (ar *apiRouter) GetOperatorInfo(r *http.Request) (int, any, error) {
	req, err := ar.readJSONRequest(r)
	if err != nil {
		return 0, nil, err
	}

	operatorInfo, err := ar.svc.GetOperatorInfo(r.Context(), req.Msg, req.Sig, req.Address, req.operatorType)
	if err != nil {
		return 0, nil, err
	}

	ar.logger.Info("Retrieved operator info",
		zap.String("nodeID", req.Address.Hex()),
		zap.Int("operator_type", int(req.operatorType)),
	)

	quotaSettings, err := services.GetQuotaJSON(req.operatorType)
	if err != nil {
		return 0, nil, err
	}

	resp := OperatorInfoResponse{
		CredentialEvents: operatorInfo.CredentialEvents,
		QuotaSettings:    &quotaSettings,
	}

	return http.StatusOK, resp, nil
}

func (ar *apiRouter) GetLifetimeStats(_ *http.Request) (int, any, error) {
	stats, err := ar.svc.GetLifetimeStats()
	if err != nil {
		return 0, nil, err
	}

	resp := LifetimeStatsResponse{
		AccessGranted: LifetimeStatsByType{
			Rocketpool: stats.AccessGrantedRocketpool,
			Solo:       stats.AccessGrantedSolo,
		},
		Users: LifetimeStatsByType{
			Rocketpool: stats.UsersRocketpool,
			Solo:       stats.UsersSolo,
		},
		Periods: PeriodStats{
			Week:  PeriodUsage(stats.Periods.Week),
			Month: PeriodUsage(stats.Periods.Month),
			Year:  PeriodUsage(stats.Periods.Year),
		},
	}

	return http.StatusOK, resp, nil
}

func NewAPIRouter(path string, svc *services.Service, origins []string, logger *zap.Logger) http.Handler {
	ah := &apiRouter{svc, logger}
	mux := http.NewServeMux()

	basePath := strings.TrimRight(path, "/")
	debug := logger.Level() == zap.DebugLevel

	register := func(suffix string, noStore bool, h func(*http.Request) (int, any, error), methods ...string) {
		allowHeader := strings.Join(slices.Concat(methods, []string{http.MethodOptions}), ", ")
		ch := cors.New(cors.Options{
			AllowedOrigins:   origins,
			AllowedMethods:   methods,
			ExposedHeaders:   []string{"Accept", "Content-Type"},
			AllowCredentials: false,
			Debug:            debug,
		})
		handler := ah.jsonHandler(h)
		dispatch := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodOptions {
				w.Header().Set("Allow", allowHeader)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if !slices.Contains(methods, req.Method) {
				w.Header().Set("Allow", allowHeader)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			handler(w, req)
		})
		wrapped := ch.Handler(dispatch)
		if noStore {
			inner := wrapped
			wrapped = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				inner.ServeHTTP(w, req)
			})
		}
		mux.Handle(basePath+suffix, wrapped)
		mux.Handle(basePath+suffix+"/{$}", wrapped)
	}

	register("/credentials", true, ah.CreateCredential, http.MethodPost)
	register("/info", true, ah.GetOperatorInfo, http.MethodGet, http.MethodPost)
	register("/stats", false, ah.GetLifetimeStats, http.MethodGet)

	return http.MaxBytesHandler(mux, 2048)
}
