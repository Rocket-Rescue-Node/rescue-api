package api

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Rocket-Rescue-Node/rescue-api/services"
	"github.com/gorilla/mux"
	"github.com/rs/cors"
	"go.uber.org/zap"
)

type apiRouter struct {
	svc    *services.Service
	logger *zap.Logger
}

func (ar *apiRouter) readJSONRequest(r *http.Request) (*CreateCredentialRequest, error) {
	out := new(CreateCredentialRequest)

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

func (ar *apiRouter) writeError(w http.ResponseWriter, r *http.Request, err error) error {
	status, msg := errorResponse(err)
	if status == http.StatusInternalServerError {
		ar.logger.Error("Internal server error",
			zap.String("method", r.Method),
			zap.String("endpoint", r.URL.Path),
			zap.Error(err),
		)
	}
	return writeJSONResponse(w, status, nil, msg)
}

func (ar *apiRouter) CreateCredential(w http.ResponseWriter, r *http.Request) error {
	// Try to read the request
	req, err := ar.readJSONRequest(r)
	if err != nil {
		return ar.writeError(w, r, err)
	}

	// Create the credential
	cred, err := ar.svc.CreateCredentialWithRetry(r.Context(), req.Msg, req.Sig, req.Address, req.operatorType)
	if err != nil {
		return ar.writeError(w, r, err)
	}

	ar.logger.Info("Created credential",
		zap.String("nodeID", hex.EncodeToString(cred.Credential.NodeId)),
		zap.Int("operator_type", int(cred.Credential.OperatorType)),
		zap.Int64("timestamp", cred.Credential.Timestamp))

	password, err := cred.Base64URLEncodePassword()
	if err != nil {
		return ar.writeError(w, r, err)
	}

	expires := time.Unix(cred.Credential.Timestamp, 0).Add(services.AuthValidityWindow(cred.Credential.OperatorType))

	resp := CreateCredentialResponse{
		Username:  cred.Base64URLEncodeUsername(),
		Password:  password,
		Timestamp: cred.Credential.Timestamp,
		ExpiresAt: expires.Unix(),
	}

	return writeJSONResponse(w, http.StatusCreated, resp, "")
}

func (ar *apiRouter) GetOperatorInfo(w http.ResponseWriter, r *http.Request) error {
	// Try to read the request
	credReq, err := ar.readJSONRequest(r)
	if err != nil {
		return ar.writeError(w, r, err)
	}

	req := (*OperatorInfoRequest)(credReq)

	// Get operator info
	operatorInfo, err := ar.svc.GetOperatorInfo(r.Context(), req.Msg, req.Sig, req.Address, req.operatorType)
	if err != nil {
		return ar.writeError(w, r, err)
	}

	// Cred events retrieved
	ar.logger.Info("Retrieved operator info",
		zap.String("nodeID", req.Address.Hex()),
		zap.Int("operator_type", int(req.operatorType)),
	)

	// Get operator quota settings
	quotaSettings, err := services.GetQuotaJSON(req.operatorType)
	if err != nil {
		return ar.writeError(w, r, err)
	}

	resp := OperatorInfoResponse{
		CredentialEvents: operatorInfo.CredentialEvents,
		QuotaSettings:    &quotaSettings,
	}

	return writeJSONResponse(w, http.StatusOK, resp, "")
}

func (ar *apiRouter) GetLifetimeStats(w http.ResponseWriter, r *http.Request) error {
	stats, err := ar.svc.GetLifetimeStats()
	if err != nil {
		return ar.writeError(w, r, err)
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

	return writeJSONResponse(w, http.StatusOK, resp, "")
}

// Wrapper to log unhandled errors.
// Note that this wrapper is only for last resort errors. For example, caused by
// error handling functions not being able to write a response to the client.
// TODO: ignore certain classes of errors, such as broken pipe,
// connection reset by peer, etc.
func (ar *apiRouter) wrapHandler(h func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			ar.logger.Error("Error handling request", zap.Error(err))
		}
	}
}

func MaxBytesReaderMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		// Limit the size of the request body to 2 KB
		r.Body = http.MaxBytesReader(w, r.Body, 2048)
		next.ServeHTTP(w, r)
	})
}

func NewAPIRouter(path string, svc *services.Service, origins []string, logger *zap.Logger) *mux.Router {
	ah := &apiRouter{svc, logger}
	r := mux.NewRouter()
	r.Use(MaxBytesReaderMiddleware)

	basePath := strings.TrimRight(path, "/")
	debug := logger.Level() == zap.DebugLevel

	register := func(suffix string, noStore bool, h http.HandlerFunc, methods ...string) {
		allowHeader := strings.Join(slices.Concat(methods, []string{http.MethodOptions}), ", ")
		ch := cors.New(cors.Options{
			AllowedOrigins:   origins,
			AllowedMethods:   methods,
			ExposedHeaders:   []string{"Accept", "Content-Type"},
			AllowCredentials: false,
			Debug:            debug,
		})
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
			h(w, req)
		})
		handler := ch.Handler(dispatch)
		if noStore {
			inner := handler
			handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				inner.ServeHTTP(w, req)
			})
		}
		r.Handle(basePath+suffix, handler)
		r.Handle(basePath+suffix+"/", handler)
	}

	register("/credentials", true, ah.wrapHandler(ah.CreateCredential), http.MethodPost)
	register("/info", true, ah.wrapHandler(ah.GetOperatorInfo), http.MethodGet, http.MethodPost)
	register("/stats", false, ah.wrapHandler(ah.GetLifetimeStats), http.MethodGet)

	return r
}
