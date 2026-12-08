package moonlight

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	v1alpha1types "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	v1alpha1client "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/typed/api/v1alpha1"
	"games-on-whales.github.io/direwolf/pkg/generic"
	"games-on-whales.github.io/direwolf/pkg/util"
	"games-on-whales.github.io/direwolf/pkg/wolfapi"
	"golang.org/x/image/webp"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

type RESTServerOptions struct {
	Port       int
	SecurePort int
	Cert       tls.Certificate
}

type RESTServer struct {
	router       *http.ServeMux
	secureRouter *http.ServeMux

	manager        *PairingManager
	wolfHTTPClient *http.Client

	PairingsLister generic.NamespacedLister[*v1alpha1types.Pairing]
	UserLister     generic.NamespacedLister[*v1alpha1types.User]
	AppLister      generic.NamespacedLister[*v1alpha1types.App]
	PodLister      generic.NamespacedLister[*v1.Pod]
	SessionLister  generic.NamespacedLister[*v1alpha1types.Session]

	SessionClient v1alpha1client.SessionInterface

	RESTServerOptions
}

func NewRESTServer(
	manager *PairingManager,
	pairingsLister generic.NamespacedLister[*v1alpha1types.Pairing],
	userLister generic.NamespacedLister[*v1alpha1types.User],
	appLister generic.NamespacedLister[*v1alpha1types.App],
	sessionLister generic.NamespacedLister[*v1alpha1types.Session],
	podsLister generic.NamespacedLister[*v1.Pod],
	sessionClient v1alpha1client.SessionInterface,
	opts RESTServerOptions,
) *RESTServer {
	ps := &RESTServer{
		router:            http.NewServeMux(),
		secureRouter:      http.NewServeMux(),
		manager:           manager,
		wolfHTTPClient:    &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}},
		PairingsLister:    pairingsLister,
		UserLister:        userLister,
		AppLister:         appLister,
		SessionLister:     sessionLister,
		PodLister:         podsLister,
		SessionClient:     sessionClient,
		RESTServerOptions: opts,
	}

	// Register routes
	ps.registerUpdates()
	ps.registerWeb()
	ps.router.HandleFunc("/serverinfo", ps.serverInfoHandler)
	ps.router.HandleFunc("/pair", ps.pairHandler)
	ps.router.HandleFunc("/unpair", ps.unpairHandler)

	ps.router.HandleFunc("/readyz", ps.readyzHandler)
	ps.router.HandleFunc("/livez", ps.livezHandler)
	ps.router.HandleFunc("/pairing/pending", ps.pendingPairingsHandler)

	ps.secureRouter.HandleFunc("/serverinfo", ps.serverInfoHandler)
	ps.secureRouter.HandleFunc("/pair", ps.pairHandler)

	ps.secureRouter.HandleFunc("/applist", ps.appListHandler)
	ps.secureRouter.HandleFunc("/launch", ps.launchHandler)
	ps.secureRouter.HandleFunc("/resume", ps.resumeHandler)
	ps.secureRouter.HandleFunc("/cancel", ps.cancelHandler)
	ps.secureRouter.HandleFunc("/appasset", ps.appAssetHandler)

	return ps
}

func requestClientIP(r *http.Request) string {
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		parts := strings.Split(forwarded, ",")
		if len(parts) > 0 {
			return strings.TrimSpace(parts[0])
		}
	}
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		return realIP
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(strings.Split(r.RemoteAddr, ":")[0])
}

func (s *RESTServer) Run(ctx context.Context) error {
	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", s.Port),
		Handler: loggingMiddleware(s.router),
	}

	secureServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", s.SecurePort),
		Handler: loggingMiddleware(s.authenticatedMiddleware(s.secureRouter)),
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{s.Cert},
			ClientAuth:   tls.RequestClientCert,
			VerifyPeerCertificate: func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
				// Accept any certificate for now during connection negotiation
				// we have a middleware that will verify the actual ceritificate
				// used and find a user for later user.
				return nil
			},
		},
	}

	ctx, cancel := context.WithCancel(ctx)
	var error atomic.Pointer[error]
	go func() {
		defer cancel()
		klog.Infof("HTTP server listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
			klog.Errorf("HTTP Server failed: %s", err)
			error.CompareAndSwap(nil, &err)
		}
	}()

	go func() {
		defer cancel()
		klog.Infof("HTTPS server listening on %s", secureServer.Addr)
		if err := secureServer.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
			klog.Errorf("HTTPS Server failed: %s", err)
			error.CompareAndSwap(nil, &err)
		}
	}()

	<-ctx.Done()
	klog.Info("Shutting down server...")
	server.Shutdown(context.Background())
	secureServer.Shutdown(context.Background())

	if err := error.Load(); err != nil {
		klog.Errorf("Server failed: %s", *err)
		return *err
	}

	return nil
}

func (s *RESTServer) readyzHandler(w http.ResponseWriter, r *http.Request) {
	// Server is ready to serve traffic as soon as HTTP & HTTPS server is UP.
	//!TODO: (And when all informers/caches are synced)
	w.WriteHeader(http.StatusOK)
}

func (s *RESTServer) livezHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// pendingPairingsHandler returns pending pairing secrets as JSON for E2E automation
func (s *RESTServer) pendingPairingsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	type response struct {
		Secrets []string `json:"secrets"`
	}

	secrets := s.manager.GetPendingSecrets()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response{Secrets: secrets})
}

func (s *RESTServer) serverInfoHandler(w http.ResponseWriter, r *http.Request) {
	// If this is HTTPS request, print the client certificate
	pairStatus := 0
	serverStatus := "SUNSHINE_SERVER_FREE"
	currentGame := ""

	if user := r.Context().Value(userContextKey{}); user != nil {
		user := user.(*v1alpha1types.User)

		// Return SERVER_BUSY if there exists any pod with direwolf/user = <user>
		pods, err := s.PodLister.List(labels.SelectorFromSet(labels.Set{
			"direwolf/user": user.Name,
		}))
		if err != nil {
			writeErrorResponse(w, 500, fmt.Errorf("failed to list pods: %s", err))
			return
		}

		if len(pods) > 0 {
			serverStatus = "SUNSHINE_SERVER_BUSY"

			currentApp, err := s.AppLister.Get(pods[0].Labels["direwolf/app"])
			if err != nil {
				writeErrorResponse(w, 500, fmt.Errorf("failed to get app: %s", err))
				return
			}

			currentGame = fmt.Sprint(currentApp.Spec.ID)
		}
		pairStatus = 1
	}

	root := ServerInfoResponse{
		Response: Response{
			StatusCode: 200,
		},
		ServerInfo: ServerInfo{
			Hostname:               "Direwolf",
			AppVersion:             "7.1.431.-1",
			GfeVersion:             "3.23.0.74",
			UniqueID:               "dd7c60f6-4b88-4ef1-be07-eeec72f96080", // Does this matter?
			MaxLumaPixelsHEVC:      1869449984,
			ServerCodecModeSupport: 65793, // Bitwise OR of various codecs. Just hardcoding HEVC and AV1 for now
			HttpsPort:              s.SecurePort,
			ExternalPort:           s.Port,
			MAC:                    "00:00:00:00:00:00", // Does this matter?
			LocalIP:                "127.0.0.1",         // Does this matter?
			SupportedDisplayModes: DisplayModes{
				Modes: []DisplayMode{
					{1280, 720, 120}, {1280, 720, 60}, {1280, 720, 30},
					{1920, 1080, 120}, {1920, 1080, 60}, {1920, 1080, 30},
					{2560, 1440, 120}, {2560, 1440, 90}, {2560, 1440, 60},
					{3840, 2160, 120}, {3840, 2160, 90}, {3840, 2160, 60},
					{7680, 4320, 120}, {7680, 4320, 90}, {7680, 4320, 60},
				},
			},
			PairStatus:  pairStatus,
			CurrentGame: currentGame, // Meant to be "last played game". But we still use current game
			State:       serverStatus,
		},
	}

	sendXML(w, root)
}

// Multiplex the multiple phases of pairing into a single handler
func (s *RESTServer) pairHandler(w http.ResponseWriter, r *http.Request) {
	klog.Infof("Handling pair request from %s", r.RemoteAddr)

	clientID := r.URL.Query().Get("uniqueid")
	clientIP := strings.Split(r.RemoteAddr, ":")[0]
	cacheKey := fmt.Sprintf("%s@%s", clientID, clientIP)

	if clientID == "" {
		sendXML(w, failPair("uniqueid required"))
		return
	}

	if r.URL.Query().Has("salt") {
		klog.Infof("Pairing phase 1 with %s\n", cacheKey)
		salt := r.URL.Query().Get("salt")
		clientCertStr := r.URL.Query().Get("clientcert")

		sendXML(w, s.manager.pairPhase1(r.Context(), cacheKey, salt, clientCertStr))
		return
	} else if r.URL.Query().Has("clientchallenge") {
		klog.Infof("Pairing phase 2 with %s\n", cacheKey)
		clientChallenge := r.URL.Query().Get("clientchallenge")

		sendXML(w, s.manager.pairPhase2(cacheKey, clientChallenge))
		return
	} else if r.URL.Query().Has("serverchallengeresp") {
		klog.Infof("Pairing phase 3 with %s\n", cacheKey)
		serverChallengeResp := r.URL.Query().Get("serverchallengeresp")

		sendXML(w, s.manager.pairPhase3(cacheKey, serverChallengeResp))
		return
	} else if r.URL.Query().Has("clientpairingsecret") {
		klog.Infof("Pairing phase 4 with %s\n", cacheKey)
		clientPairingSecret := r.URL.Query().Get("clientpairingsecret")

		sendXML(w, s.manager.pairPhase4(cacheKey, clientPairingSecret))
		return
	} else if phrase := r.URL.Query().Get("phrase"); phrase == "pairchallenge" {
		klog.Infof("Pairing phase 5 with %s\n", cacheKey)
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			sendXML(w, failPair("Client cert required"))
			return
		}
		sendXML(w, PairingResponse{Paired: 1, Response: Response{StatusCode: 200}})
		return
	}

	sendXML(w, failPair("Invalid pairing request"))
}

func (s *RESTServer) unpairHandler(w http.ResponseWriter, r *http.Request) {
	klog.Infof("Handling unpair request from %s", r.RemoteAddr)
	if r.Method == "GET" {
		clientIP := strings.Split(r.RemoteAddr, ":")[0]
		clientID := r.URL.Query().Get("uniqueid")
		cacheKey := fmt.Sprintf("%s@%s", clientID, clientIP)

		if err := s.manager.Unpair(cacheKey); err != nil {
			writeErrorResponse(w, 500, err)
			return
		}

		sendXML(w, Response{StatusCode: 200})
	}
}

func (s *RESTServer) pinHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	klog.Infof("Handling %v pin request from %s", r.Method, r.RemoteAddr)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		servePINPage(w, r)
		return
	}

	// Handle POST /pin
	if r.Method == "POST" {
		type PinRequest struct {
			Pin    string `json:"pin"`
			Secret string `json:"secret"`
		}

		var req PinRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte("Invalid request"))
			return
		}

		if len(req.Pin) != 4 || strings.Trim(req.Pin, "0123456789") != "" || req.Secret == "" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte("Enter the four-digit PIN shown in Moonlight and use the current pairing request."))
			return
		}

		// Provide the pin to the pair manager
		err := s.manager.PostPin(req.Secret, req.Pin)
		if errors.Is(err, ErrInactivePIN) {
			http.Error(w, err.Error(), http.StatusGone)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(err.Error()))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
		return
	}

	w.WriteHeader(http.StatusBadRequest)
	w.Write([]byte("Invalid pin request"))
}

func (s *RESTServer) appListHandler(w http.ResponseWriter, r *http.Request) {
	apps, err := s.AppLister.List(nil)
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to list apps: %s", err))
		return
	}

	appsList := make([]App, 0, len(apps))
	for _, app := range apps {
		appsList = append(appsList, App{
			AppSpec: app.Spec,
		})
	}

	sendXML(w, AppListResponse{
		Response: Response{
			StatusCode: 200,
		},
		Apps: appsList,
	})
}

func parseVideoMode(mode string) (width, height, refreshRate int, err error) {
	if mode == "" {
		mode = "1920x1080x60"
	}
	parts := strings.Split(mode, "x")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("invalid mode: %s; expected positive width x height x refresh rate", mode)
	}
	values := [3]int{}
	for i, part := range parts {
		value, parseErr := strconv.Atoi(part)
		if parseErr != nil || value <= 0 {
			return 0, 0, 0, fmt.Errorf("invalid mode: %s; dimensions and refresh rate must be positive integers", mode)
		}
		values[i] = value
	}
	return values[0], values[1], values[2], nil
}

func (s *RESTServer) createSessionForUser(w http.ResponseWriter, r *http.Request) string {
	appID := r.URL.Query().Get("appid")
	mode := r.URL.Query().Get("mode")
	rikey := r.URL.Query().Get("rikey")
	rikeyID := r.URL.Query().Get("rikeyid")
	surroundAudioInfo := r.URL.Query().Get("surroundAudioInfo")

	if appID == "" {
		writeErrorResponse(w, 400, fmt.Errorf("appid required"))
		return ""
	}

	if rikey == "" {
		writeErrorResponse(w, 400, fmt.Errorf("rikey required"))
		return ""
	}

	if rikeyID == "" {
		writeErrorResponse(w, 400, fmt.Errorf("rikeyid required"))
		return ""
	}

	width, height, refreshRate, err := parseVideoMode(mode)
	if err != nil {
		writeErrorResponse(w, 400, err)
		return ""
	}

	if surroundAudioInfo == "" {
		surroundAudioInfo = "196610"
	}

	surroundFlags, err := strconv.Atoi(surroundAudioInfo)
	if err != nil {
		writeErrorResponse(w, 400, fmt.Errorf("invalid surroundAudioInfo: %s", surroundAudioInfo))
		return ""
	}

	app, err := s.getAppByID(appID)
	if err != nil {
		writeErrorResponse(w, 404, fmt.Errorf("app not found: %s", err))
		return ""
	}

	user := r.Context().Value(userContextKey{}).(*v1alpha1types.User)
	pairing := r.Context().Value(pairingContextKey{}).(*v1alpha1types.Pairing)
	clientIP := requestClientIP(r)

	if err := s.stopSessionsForUser(r.Context(), user); err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to stop existing sessions: %s", err))
		return ""
	}

	klog.Infof("Launching app %s for user %s", app.ObjectMeta.Name, user.ObjectMeta.Name)
	annotations := map[string]string{
		"direwolf/pairing": pairing.ObjectMeta.Name,
	}
	if clientIP != "" {
		annotations["direwolf/client-ip"] = clientIP
	}

	session, err := s.SessionClient.Create(
		r.Context(),
		&v1alpha1types.Session{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: fmt.Sprintf("%s-%s-", user.Name, app.Name),
				Namespace:    pairing.Namespace,
				Labels: map[string]string{
					"direwolf":      "true",
					"direwolf/app":  app.ObjectMeta.Name,
					"direwolf/user": user.ObjectMeta.Name,
				},
				Annotations: annotations,
			},
			Spec: v1alpha1types.SessionSpec{
				GameReference: v1alpha1types.GameReference{
					Name: app.ObjectMeta.Name,
				},
				PairingReference: v1alpha1types.PairingReference{
					Name: pairing.ObjectMeta.Name,
				},
				UserReference: v1alpha1types.UserReference{
					Name: user.ObjectMeta.Name,
				},
				//!TODO: Unused. v1alpha2 Gateway types are not widely supported
				GatewayReference: v1alpha1types.GatewayReference{
					Name:      "unused",
					Namespace: "unused",
				},
				Config: v1alpha1types.SessionInfo{
					AESIV:              rikeyID,
					AESKey:             rikey,
					SurroundAudioFlags: surroundFlags,
					VideoWidth:         width,
					VideoHeight:        height,
					VideoRefreshRate:   refreshRate,
				},
			},
		},
		metav1.CreateOptions{
			FieldManager: "direwolf-launch",
		},
	)
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to create session: %s", err))
		return ""
	}

	// Wait for session to be created by the direwolf controller
	var streamURL string
	// Increased timeout to 90s to allow for pod scheduling, image pulls, and GPU allocation
	err = wait.PollUntilContextTimeout(r.Context(), 250*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		session, err := s.SessionClient.Get(ctx, session.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}

		if session.Status.StreamURL == "" {
			return false, nil
		}
		streamURL = session.Status.StreamURL
		return true, nil
	})
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to launch app: %s", err))
		return ""
	}

	klog.Infof("[RTSP DEBUG] Returning streamURL to client: %s", streamURL)
	return streamURL
}

func (s *RESTServer) launchHandler(w http.ResponseWriter, r *http.Request) {
	streamURL := s.createSessionForUser(w, r)
	if streamURL == "" {
		return // error already written by createSessionForUser
	}

	sendXML(w, LaunchResponse{
		Response: Response{
			StatusCode: 200,
		},
		RTSPSessionURL: streamURL,
		GameSession:    1,
	})
}

func (s *RESTServer) resumeHandler(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value(userContextKey{}).(*v1alpha1types.User)
	mode := r.URL.Query().Get("mode")
	width, height, refreshRate, err := parseVideoMode(mode)
	if err != nil {
		writeErrorResponse(w, 400, err)
		return
	}

	// Check for existing active sessions for this user
	sessions, err := s.SessionLister.List(labels.SelectorFromSet(labels.Set{
		"direwolf/user": user.Name,
	}))
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to list sessions: %s", err))
		return
	}

	// If there's an existing session with a stream URL, resume it directly
	for _, session := range sessions {
		if session.Status.StreamURL != "" {
			config := session.Spec.Config
			if mode != "" && (width != config.VideoWidth || height != config.VideoHeight || refreshRate != config.VideoRefreshRate) {
				sendResumeError(w, 409, fmt.Sprintf("running session uses %dx%dx%d; quit the running app in Moonlight and launch again to use %s", config.VideoWidth, config.VideoHeight, config.VideoRefreshRate, mode))
				return
			}
			if session.DeletionTimestamp != nil || session.Status.WolfSessionID == "" || session.Status.ServiceName == "" {
				sendResumeError(w, 409, "stream is no longer available; quit the running app in Moonlight and launch again")
				return
			}
			key, iv := r.URL.Query().Get("rikey"), r.URL.Query().Get("rikeyid")
			if key == "" || iv == "" {
				sendResumeError(w, 400, "rikey and rikeyid are required")
				return
			}
			client := wolfapi.NewClient(fmt.Sprintf("https://%s.%s.svc:8443", session.Status.ServiceName, session.Namespace), s.wolfHTTPClient)
			liveSessions, err := client.ListSessions(r.Context())
			if err != nil {
				klog.ErrorS(err, "Failed to confirm resume stream")
				sendResumeError(w, 503, "cannot confirm the running stream; try again or quit the app in Moonlight and launch again")
				return
			}
			var liveSession *wolfapi.Session
			for _, live := range liveSessions {
				if live.ClientID == session.Status.WolfSessionID {
					liveCopy := live
					liveSession = &liveCopy
					break
				}
			}
			if liveSession == nil {
				sendResumeError(w, 409, "stream has stopped; quit the running app in Moonlight and launch again")
				return
			}

			rotated := liveSession.AESKey != key || liveSession.AESIV != iv
			if rotated {
				if err := client.ResumeSession(r.Context(), session.Status.WolfSessionID, key, iv, requestClientIP(r)); err != nil {
					klog.ErrorS(err, "Failed to rotate resume stream keys", "session", session.Name)
					sendResumeError(w, 503, "cannot prepare the running stream for resume; try again")
					return
				}
			}

			if config.AESKey != key || config.AESIV != iv {
				if err := s.persistSessionStreamKeys(r.Context(), session, key, iv); err != nil {
					klog.ErrorS(err, "Failed to persist resume stream keys", "session", session.Name)
					if rotated {
						rollbackErr := client.ResumeSession(r.Context(), session.Status.WolfSessionID, liveSession.AESKey, liveSession.AESIV, liveSession.ClientIP)
						if rollbackErr != nil {
							klog.ErrorS(rollbackErr, "Failed to roll back resume stream keys", "session", session.Name)
						}
					}
					sendResumeError(w, 503, "cannot save the resumed stream state; try again")
					return
				}
			}
			klog.Infof("Resuming existing session %s for user %s (streamURL: %s)",
				session.Name, user.Name, session.Status.StreamURL)
			sendXML(w, ResumeResponse{
				Response: Response{
					StatusCode: 200,
				},
				RTSPSessionURL: session.Status.StreamURL,
				Resume:         1,
			})
			return
		}
	}

	// No active session found — create a new one but respond with ResumeResponse
	// Moonlight protocol requires <resume> field (not <gamesession>) when verb is "resume"
	klog.Infof("No active session found for user %s, launching new session via resume", user.Name)
	streamURL := s.createSessionForUser(w, r)
	if streamURL == "" {
		return // error already written by createSessionForUser
	}

	sendXML(w, ResumeResponse{
		Response: Response{
			StatusCode: 200,
		},
		RTSPSessionURL: streamURL,
		Resume:         1,
	})
}

func (s *RESTServer) persistSessionStreamKeys(ctx context.Context, expected *v1alpha1types.Session, key, iv string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := s.SessionClient.Get(ctx, expected.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.DeletionTimestamp != nil || current.Status.WolfSessionID != expected.Status.WolfSessionID || current.Status.ServiceName != expected.Status.ServiceName {
			return fmt.Errorf("session changed while preparing resume")
		}
		current.Spec.Config.AESKey = key
		current.Spec.Config.AESIV = iv
		_, err = s.SessionClient.Update(ctx, current, metav1.UpdateOptions{FieldManager: "direwolf-resume"})
		return err
	})
}

func sendResumeError(w http.ResponseWriter, status int, message string) {
	body, err := xml.Marshal(Response{StatusCode: status, StatusMessage: message})
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to marshal resume response: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(append([]byte(xml.Header), body...)); err != nil {
		klog.ErrorS(err, "Failed to write resume response")
	}
}

func (s *RESTServer) cancelHandler(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value(userContextKey{}).(*v1alpha1types.User)

	_, err := s.beginStopSessionsForUser(r.Context(), user)
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to cancel session: %s", err))
		return
	}
	sendXML(w, Response{StatusCode: 200})
}

func (s *RESTServer) beginStopSessionsForUser(ctx context.Context, user *v1alpha1types.User) ([]*v1alpha1types.Session, error) {
	sessions, err := s.SessionLister.List(labels.SelectorFromSet(labels.Set{
		"direwolf/user": user.Name,
	}))
	if err != nil {
		return nil, fmt.Errorf("failed to list sessions: %w", err)
	}

	propagation := metav1.DeletePropagationForeground
	for _, session := range sessions {
		if err := s.SessionClient.Delete(ctx, session.Name, metav1.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to delete session: %w", err)
		}
	}

	return sessions, nil
}

func (s *RESTServer) stopSessionsForUser(ctx context.Context, user *v1alpha1types.User) error {
	sessions, err := s.beginStopSessionsForUser(ctx, user)
	if err != nil {
		return err
	}

	err = wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		pods, err := s.PodLister.List(labels.SelectorFromSet(labels.Set{
			"direwolf/user": user.Name,
		}))
		if err != nil {
			return false, err
		}
		if len(pods) != 0 {
			return false, nil
		}
		for _, session := range sessions {
			_, err := s.SessionClient.Get(ctx, session.Name, metav1.GetOptions{})
			if err == nil {
				return false, nil
			}
			if !k8serrors.IsNotFound(err) {
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed to wait for pods to be cleaned up: %w", err)
	}
	return nil
}

func (s *RESTServer) appAssetHandler(w http.ResponseWriter, r *http.Request) {
	appID := r.URL.Query().Get("appid")
	if appID == "" {
		writeErrorResponse(w, 400, fmt.Errorf("appid required"))
		return
	}

	app, err := s.getAppByID(appID)
	if err != nil {
		writeErrorResponse(w, 404, fmt.Errorf("app not found: %s", err))
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(200)

	img, err := webp.Decode(bytes.NewReader(app.Spec.AppAssetWebP))
	if err != nil {
		klog.Infof("Failed to decode webp: %s", err)
		return
	}

	pngData := new(bytes.Buffer)
	if err := png.Encode(pngData, img); err != nil {
		klog.Infof("Failed to encode png: %s", err)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(pngData.Len()))
	_, err = io.Copy(w, pngData)
	if err != nil {
		klog.Infof("Failed to write png: %s", err)
		return
	}
	klog.Infof("Sent app asset for %s", appID)
}

func writeErrorResponse(w http.ResponseWriter, status int, err error) {
	klog.Error(err)

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))

	// First attempt to serialize as XML with the message. If that fails, just
	// send unfallible statuscode
	if bytes, err := xml.Marshal(Response{
		StatusCode:    status,
		StatusMessage: err.Error(),
	}); err == nil {
		w.Write(bytes)
	} else {
		klog.ErrorS(err, "Failed to marshal XML. Just sending status code")
		w.Write(fmt.Appendf(nil, `<root status_code="%d"></root>`, status))
	}

	klog.ErrorS(err, "Sent error response", "status", status)
}

func sendXML(w http.ResponseWriter, resp Responsable) {
	bytes, err := xml.Marshal(resp)
	if err != nil {
		writeErrorResponse(w, 500, fmt.Errorf("failed to marshal XML: %s", err))
		return
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(resp.GetStatusCode())
	w.Write([]byte(xml.Header))
	w.Write(bytes)

	if resp.GetStatusCode() != 200 {
		klog.Info("Sent response", string(bytes))
	} else {
		klog.Info("Sent response", string(bytes))
	}
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		if r.URL.Path != "/serverinfo" {

			klog.Infof("%s %s %s %v %s", r.Proto, r.Method, r.URL.Path, r.URL.Query(), r.RemoteAddr)
			next.ServeHTTP(w, r)
			klog.Infof("Completed in %s", time.Since(start))
		} else {
			next.ServeHTTP(w, r)
		}
	})
}

type userContextKey struct{}
type pairingContextKey struct{}

// Grabs fingerprint of client cert, finds associated user in backend and attaches
// it to the request context.
func (s *RESTServer) authenticatedMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			writeErrorResponse(w, 401, fmt.Errorf("client cert required"))
			return
		}

		fingerprint := hex.EncodeToString(util.Hash(r.TLS.PeerCertificates[0].Raw))
		pairing, err := s.PairingsLister.Get(fingerprint)
		if err != nil {
			writeErrorResponse(w, 401, fmt.Errorf("client %s not paired", fingerprint))
			return
		}

		user, err := s.UserLister.Get(pairing.Spec.UserReference.Name)
		if err != nil {
			writeErrorResponse(w, 401, fmt.Errorf("user not found"))
			return
		}

		ctx := context.WithValue(r.Context(), userContextKey{}, user)
		ctx = context.WithValue(ctx, pairingContextKey{}, pairing)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *RESTServer) getAppByID(appID string) (*v1alpha1types.App, error) {
	intParsedAppID, err := strconv.Atoi(appID)
	if err != nil {
		return nil, fmt.Errorf("app id must be an integer")
	}

	apps, err := s.AppLister.List(nil)
	if err != nil {
		return nil, err
	}

	for _, app := range apps {
		if app.Spec.ID == intParsedAppID {
			return app, nil
		}
	}

	return nil, fmt.Errorf("app not found")
}
