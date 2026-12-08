package moonlight

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	api "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	"games-on-whales.github.io/direwolf/pkg/generic"
	"games-on-whales.github.io/direwolf/pkg/wolfapi"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type resumeAgentCall struct {
	SessionID string `json:"session_id"`
	AESKey    string `json:"aes_key"`
	AESIV     string `json:"aes_iv"`
	ClientIP  string `json:"client_ip"`
}

func attachResumeAgent(t *testing.T, s *RESTServer, listStatus, resumeStatus int, live []wolfapi.Session) *[]resumeAgentCall {
	t.Helper()
	calls := &[]resumeAgentCall{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "stream.house.svc:8443", r.Host)
		switch r.URL.Path {
		case "/api/v1/sessions":
			require.Equal(t, http.MethodGet, r.Method)
			w.WriteHeader(listStatus)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"success": true, "sessions": live}))
		case "/api/v1/sessions/resume":
			require.Equal(t, http.MethodPost, r.Method)
			var call resumeAgentCall
			require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
			*calls = append(*calls, call)
			w.WriteHeader(resumeStatus)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"success": resumeStatus >= 200 && resumeStatus < 300, "error": "resume failed"}))
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	s.wolfHTTPClient = &http.Client{Transport: transport, Timeout: time.Second}
	return calls
}

func TestResumeRotatesKeysForLiveWolfSession(t *testing.T) {
	for _, tc := range []struct {
		name, key, iv                      string
		listStatus, resumeStatus, expected int
		live                               []wolfapi.Session
		expectResume, expectPersist        bool
	}{
		{"live", "key", "iv", 200, 200, 200, []wolfapi.Session{{ClientID: "wolf-1", ClientIP: "192.0.2.9", AESKey: "key", AESIV: "iv"}}, false, false},
		{"stopped", "key", "iv", 200, 200, 409, nil, false, false},
		{"stale_id", "key", "iv", 200, 200, 409, []wolfapi.Session{{ClientID: "another-session", AESKey: "key", AESIV: "iv"}}, false, false},
		{"stale_keys", "key", "iv", 200, 200, 200, []wolfapi.Session{{ClientID: "wolf-1", ClientIP: "192.0.2.9", AESKey: "old-key", AESIV: "iv"}}, true, false},
		{"new_key", "new-key", "iv", 200, 200, 200, []wolfapi.Session{{ClientID: "wolf-1", ClientIP: "192.0.2.9", AESKey: "key", AESIV: "iv"}}, true, true},
		{"new_iv", "key", "new-iv", 200, 200, 200, []wolfapi.Session{{ClientID: "wolf-1", ClientIP: "192.0.2.9", AESKey: "key", AESIV: "iv"}}, true, true},
		{"list_error", "key", "iv", 503, 200, 503, []wolfapi.Session{{ClientID: "wolf-1", AESKey: "key", AESIV: "iv"}}, false, false},
		{"resume_error", "new-key", "iv", 200, 503, 503, []wolfapi.Session{{ClientID: "wolf-1", AESKey: "key", AESIV: "iv"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, client, ctx := resolutionRESTFixture(t)
			session := &api.Session{ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: "house", Labels: map[string]string{"direwolf/user": "jeff"}}, Spec: api.SessionSpec{Config: api.SessionInfo{AESKey: "key", AESIV: "iv", VideoWidth: 1920, VideoHeight: 1080, VideoRefreshRate: 60}}, Status: api.SessionStatus{ServiceName: "stream", WolfSessionID: "wolf-1", StreamURL: "rtsp://192.168.1.221:48010"}}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(session))
			s.SessionLister = generic.NewLister[*api.Session](indexer).Namespaced("house")
			calls := attachResumeAgent(t, s, tc.listStatus, tc.resumeStatus, tc.live)
			response := httptest.NewRecorder()
			s.resumeHandler(response, httptest.NewRequest("GET", "/resume?mode=1920x1080x60&rikey="+tc.key+"&rikeyid="+tc.iv, nil).WithContext(ctx))
			require.Equal(t, http.StatusOK, response.Code)
			var result ResumeResponse
			require.NoError(t, xml.Unmarshal(response.Body.Bytes(), &result))
			require.Equal(t, tc.expected, result.StatusCode)
			if tc.expected == 200 {
				require.Equal(t, 1, result.Resume)
				require.Equal(t, session.Status.StreamURL, result.RTSPSessionURL)
			} else {
				require.NotEmpty(t, result.StatusMessage)
				require.Zero(t, result.Resume)
				require.Empty(t, result.RTSPSessionURL)
			}
			if tc.expectResume {
				require.Len(t, *calls, 1)
				require.Equal(t, "wolf-1", (*calls)[0].SessionID)
				require.Equal(t, tc.key, (*calls)[0].AESKey)
				require.Equal(t, tc.iv, (*calls)[0].AESIV)
			} else {
				require.Empty(t, *calls)
			}
			persisted, getErr := client.DirewolfV1alpha1().Sessions("house").Get(ctx, "active", metav1.GetOptions{})
			require.NoError(t, getErr)
			if tc.expectPersist {
				require.Equal(t, tc.key, persisted.Spec.Config.AESKey)
				require.Equal(t, tc.iv, persisted.Spec.Config.AESIV)
			} else {
				require.Equal(t, "key", persisted.Spec.Config.AESKey)
				require.Equal(t, "iv", persisted.Spec.Config.AESIV)
			}
		})
	}
}

func TestResumeRollsBackWolfKeysWhenSessionUpdateFails(t *testing.T) {
	s, client, ctx := resolutionRESTFixture(t)
	session := &api.Session{ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: "house", Labels: map[string]string{"direwolf/user": "jeff"}}, Spec: api.SessionSpec{Config: api.SessionInfo{AESKey: "old-key", AESIV: "old-iv", VideoWidth: 1920, VideoHeight: 1080, VideoRefreshRate: 60}}, Status: api.SessionStatus{ServiceName: "stream", WolfSessionID: "wolf-1", StreamURL: "rtsp://192.168.1.221:48010"}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(session))
	s.SessionLister = generic.NewLister[*api.Session](indexer).Namespaced("house")
	_, err := client.DirewolfV1alpha1().Sessions("house").Update(ctx, session, metav1.UpdateOptions{})
	require.NoError(t, err)
	client.ClearActions()
	client.PrependReactor("update", "sessions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	calls := attachResumeAgent(t, s, 200, 200, []wolfapi.Session{{ClientID: "wolf-1", ClientIP: "192.0.2.9", AESKey: "old-key", AESIV: "old-iv"}})
	response := httptest.NewRecorder()
	s.resumeHandler(response, httptest.NewRequest("GET", "/resume?mode=1920x1080x60&rikey=new-key&rikeyid=new-iv", nil).WithContext(ctx))

	var result ResumeResponse
	require.NoError(t, xml.Unmarshal(response.Body.Bytes(), &result))
	require.Equal(t, 503, result.StatusCode)
	require.Len(t, *calls, 2)
	require.Equal(t, "new-key", (*calls)[0].AESKey)
	require.Equal(t, "new-iv", (*calls)[0].AESIV)
	require.Equal(t, "old-key", (*calls)[1].AESKey)
	require.Equal(t, "old-iv", (*calls)[1].AESIV)
}
