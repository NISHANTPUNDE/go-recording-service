package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
	"github.com/pion/webrtc/v3/pkg/media/oggwriter"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// === Online Users Management ===
type OnlineUser struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Conn   *websocket.Conn `json:"-"`
	connMu sync.Mutex      `json:"-"`
	InCall bool            `json:"inCall"`
	RoomID string          `json:"roomId,omitempty"`
}

var onlineUsers = make(map[string]*OnlineUser)
var onlineUsersMu sync.RWMutex

// Room holds all clients in a room
type Room struct {
	ID            string
	Clients       map[string]*Client
	AdminID       string
	AdminName     string
	AdminFolder   string
	Recording     bool
	CreatedAt     time.Time
	OutputSSRC    uint32
	ActiveSpeaker string
	LastSpoke     time.Time
	UserTracks    map[string]*webrtc.TrackLocalStaticRTP
	UserTrackSeq  map[string]uint16
	UserTrackTs   map[string]uint32
	mu            sync.RWMutex
}

// Client represents a connected user in a call
type Client struct {
	ID           string
	Name         string
	Role         string // "admin" or "user"
	Conn         *websocket.Conn
	connMu       sync.Mutex
	PC           *webrtc.PeerConnection
	AudioTrack   *webrtc.TrackRemote
	OutputTrack  *webrtc.TrackLocalStaticRTP
	OggWriter    *oggwriter.OggWriter
	OggFilename  string
	PacketCount  int64
	JoinedAt     time.Time
	outSeqNum    uint16
	outTimestamp uint32
	outMu        sync.Mutex
	// Per-sender tracking for multi-user audio
	senderSeq  map[string]uint16
	senderTs   map[string]uint32
	senderSSRC map[string]uint32
}

// FileMetadata stores delay info for merging
type FileMetadata struct {
	Filename string
	DelayMs  int64
}

var rooms = make(map[string]*Room)
var roomsMu sync.Mutex

var recordingMeta = make(map[string][]FileMetadata)
var metaMu sync.Mutex

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}

	corsHandler := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusOK)
				return
			}
			h(w, r)
		}
	}

	http.HandleFunc("/ws", handleWebSocket)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("OK"))
	})
	http.HandleFunc("/recordings", corsHandler(handleListRecordings))
	http.HandleFunc("/recordings/", corsHandler(handleRecordingFile))

	log.Printf("[GO-SFU] Starting on port %s (Demo Mode - No Login)", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}

func handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("WebSocket upgrade error:", err)
		return
	}
	defer conn.Close()

	var currentUserID string
	var connRoomID, connClientID string

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			log.Println("Read error:", err)
			// Clean up on disconnect
			if currentUserID != "" {
				handleUserDisconnect(currentUserID)
			}
			if connRoomID != "" && connClientID != "" {
				handleLeaveRoom(map[string]interface{}{
					"roomId":   connRoomID,
					"clientId": connClientID,
				})
			}
			break
		}

		var message map[string]interface{}
		if err := json.Unmarshal(msg, &message); err != nil {
			continue
		}

		msgType, _ := message["type"].(string)

		switch msgType {
		case "register":
			// User comes online with a name
			currentUserID = handleRegister(conn, message)
		case "get-online-users":
			sendOnlineUsers(conn)
		case "get-active-rooms":
			sendActiveRooms(conn)
		case "create-room":
			roomID := handleCreateRoom(conn, message)
			connRoomID = roomID
			connClientID, _ = message["userId"].(string)
		case "join-room":
			handleJoinRoom(conn, message)
			connRoomID, _ = message["roomId"].(string)
			connClientID, _ = message["clientId"].(string)
		case "invite-user":
			handleInviteUser(message)
		case "offer":
			handleOffer(conn, message)
		case "ice-candidate":
			handleICECandidate(conn, message)
		case "leave-room":
			handleLeaveRoom(message)
			connRoomID, connClientID = "", ""
		case "end-room":
			handleEndRoom(message)
			connRoomID, connClientID = "", ""
		case "renegotiate-answer":
			handleRenegotiateAnswer(message)
		}
	}
}

// === Online User Management ===

func handleRegister(conn *websocket.Conn, msg map[string]interface{}) string {
	userID := fmt.Sprintf("%d", time.Now().UnixNano())
	name := msg["name"].(string)

	user := &OnlineUser{
		ID:     userID,
		Name:   name,
		Conn:   conn,
		InCall: false,
	}

	onlineUsersMu.Lock()
	onlineUsers[userID] = user
	onlineUsersMu.Unlock()

	// Send registration confirmation
	response := map[string]interface{}{
		"type":   "registered",
		"userId": userID,
		"name":   name,
	}
	data, _ := json.Marshal(response)
	conn.WriteMessage(websocket.TextMessage, data)

	// Broadcast updated online users to everyone
	broadcastOnlineUsers()

	log.Printf("[GO-SFU] User registered: %s (%s)", name, userID)
	return userID
}

func handleUserDisconnect(userID string) {
	onlineUsersMu.Lock()
	delete(onlineUsers, userID)
	onlineUsersMu.Unlock()
	broadcastOnlineUsers()
	log.Printf("[GO-SFU] User disconnected: %s", userID)
}

func sendOnlineUsers(conn *websocket.Conn) {
	onlineUsersMu.RLock()
	users := make([]map[string]interface{}, 0, len(onlineUsers))
	for _, u := range onlineUsers {
		users = append(users, map[string]interface{}{
			"id":     u.ID,
			"name":   u.Name,
			"inCall": u.InCall,
			"roomId": u.RoomID,
		})
	}
	onlineUsersMu.RUnlock()

	response := map[string]interface{}{
		"type":  "online-users",
		"users": users,
	}
	data, _ := json.Marshal(response)
	conn.WriteMessage(websocket.TextMessage, data)
}

func broadcastOnlineUsers() {
	onlineUsersMu.RLock()
	users := make([]map[string]interface{}, 0, len(onlineUsers))
	for _, u := range onlineUsers {
		users = append(users, map[string]interface{}{
			"id":     u.ID,
			"name":   u.Name,
			"inCall": u.InCall,
			"roomId": u.RoomID,
		})
	}
	onlineUsersMu.RUnlock()

	response := map[string]interface{}{
		"type":  "online-users",
		"users": users,
	}
	data, _ := json.Marshal(response)

	onlineUsersMu.RLock()
	for _, u := range onlineUsers {
		u.connMu.Lock()
		u.Conn.WriteMessage(websocket.TextMessage, data)
		u.connMu.Unlock()
	}
	onlineUsersMu.RUnlock()
}

func sendActiveRooms(conn *websocket.Conn) {
	roomsMu.Lock()
	activeRooms := make([]map[string]interface{}, 0)
	for _, room := range rooms {
		room.mu.RLock()
		activeRooms = append(activeRooms, map[string]interface{}{
			"id":               room.ID,
			"adminName":        room.AdminName,
			"participantCount": len(room.Clients),
		})
		room.mu.RUnlock()
	}
	roomsMu.Unlock()

	response := map[string]interface{}{
		"type":  "active-rooms",
		"rooms": activeRooms,
	}
	data, _ := json.Marshal(response)
	conn.WriteMessage(websocket.TextMessage, data)
}

// === Room Management ===

func handleCreateRoom(conn *websocket.Conn, msg map[string]interface{}) string {
	userID := msg["userId"].(string)
	userName := msg["userName"].(string)
	roomID := fmt.Sprintf("%06d", time.Now().UnixNano()%1000000)
	now := time.Now()

	adminFolder := fmt.Sprintf("recordings/%s", roomID)
	os.MkdirAll(adminFolder, 0755)

	room := &Room{
		ID:           roomID,
		Clients:      make(map[string]*Client),
		AdminID:      userID,
		AdminName:    userName,
		AdminFolder:  adminFolder,
		Recording:    true,
		CreatedAt:    now,
		OutputSSRC:   uint32(time.Now().UnixNano() & 0xFFFFFFFF),
		UserTracks:   make(map[string]*webrtc.TrackLocalStaticRTP),
		UserTrackSeq: make(map[string]uint16),
		UserTrackTs:  make(map[string]uint32),
	}

	roomsMu.Lock()
	rooms[roomID] = room
	roomsMu.Unlock()

	// Update user status
	onlineUsersMu.Lock()
	if user, exists := onlineUsers[userID]; exists {
		user.InCall = true
		user.RoomID = roomID
	}
	onlineUsersMu.Unlock()

	// Send room created response
	response := map[string]interface{}{
		"type":      "room-created",
		"roomId":    roomID,
		"adminId":   userID,
		"adminName": userName,
	}
	data, _ := json.Marshal(response)
	conn.WriteMessage(websocket.TextMessage, data)

	broadcastOnlineUsers()
	log.Printf("[GO-SFU] Room created: %s by %s", roomID, userName)
	return roomID
}

func handleInviteUser(msg map[string]interface{}) {
	roomID := msg["roomId"].(string)
	targetUserID := msg["targetUserId"].(string)
	inviterName := msg["inviterName"].(string)

	onlineUsersMu.RLock()
	targetUser, exists := onlineUsers[targetUserID]
	onlineUsersMu.RUnlock()

	if exists && !targetUser.InCall {
		invite := map[string]interface{}{
			"type":        "call-invite",
			"roomId":      roomID,
			"inviterName": inviterName,
		}
		data, _ := json.Marshal(invite)
		targetUser.connMu.Lock()
		targetUser.Conn.WriteMessage(websocket.TextMessage, data)
		targetUser.connMu.Unlock()
		log.Printf("[GO-SFU] Invite sent to %s for room %s", targetUserID, roomID)
	}
}

func handleJoinRoom(conn *websocket.Conn, msg map[string]interface{}) {
	roomID := msg["roomId"].(string)
	clientID := msg["clientId"].(string)
	userName, _ := msg["userName"].(string)
	role := msg["role"].(string)
	now := time.Now()

	roomsMu.Lock()
	room, exists := rooms[roomID]
	if !exists {
		roomsMu.Unlock()
		response := map[string]interface{}{
			"type":  "error",
			"error": "Room not found",
		}
		data, _ := json.Marshal(response)
		conn.WriteMessage(websocket.TextMessage, data)
		return
	}
	roomsMu.Unlock()

	delayMs := now.Sub(room.CreatedAt).Milliseconds()
	if delayMs < 0 {
		delayMs = 0
	}

	var oggWriter *oggwriter.OggWriter
	var oggFilename string

	if room.AdminFolder != "" {
		oggFilename = fmt.Sprintf("%s/%s_%s_%s.ogg", room.AdminFolder, roomID, role, clientID[:8])
		var err error
		oggWriter, err = oggwriter.New(oggFilename, 48000, 2)
		if err != nil {
			log.Printf("[GO-SFU] OGG writer error: %v", err)
		} else {
			metaMu.Lock()
			recordingMeta[roomID] = append(recordingMeta[roomID], FileMetadata{
				Filename: oggFilename,
				DelayMs:  delayMs,
			})
			metaMu.Unlock()
			log.Printf("[GO-SFU] Recording started: %s (Delay: %d ms)", oggFilename, delayMs)
		}
	}

	m := &webrtc.MediaEngine{}
	m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio)

	api := webrtc.NewAPI(webrtc.WithMediaEngine(m))
	config := webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}},
		},
	}

	pc, err := api.NewPeerConnection(config)
	if err != nil {
		log.Println("PC creation error:", err)
		return
	}

	outputTrack, _ := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		fmt.Sprintf("audio-%s", clientID),
		fmt.Sprintf("stream-%s", clientID),
	)

	sender, _ := pc.AddTrack(outputTrack)
	go func() {
		rtcpBuf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(rtcpBuf); err != nil {
				return
			}
		}
	}()

	client := &Client{
		ID:          clientID,
		Name:        userName,
		Role:        role,
		Conn:        conn,
		PC:          pc,
		OutputTrack: outputTrack,
		OggWriter:   oggWriter,
		OggFilename: oggFilename,
		JoinedAt:    now,
	}

	room.mu.Lock()
	room.Clients[clientID] = client
	participants := make([]map[string]interface{}, 0, len(room.Clients))
	for _, c := range room.Clients {
		participants = append(participants, map[string]interface{}{
			"id":   c.ID,
			"name": c.Name,
			"role": c.Role,
		})
	}
	room.mu.Unlock()

	// Update online user status
	onlineUsersMu.Lock()
	if user, exists := onlineUsers[clientID]; exists {
		user.InCall = true
		user.RoomID = roomID
	}
	onlineUsersMu.Unlock()

	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		log.Printf("[GO-SFU] Audio track from %s (%s, role: %s)", userName, clientID, role)
		client.AudioTrack = track

		go func() {
			for {
				rtpPacket, _, err := track.ReadRTP()
				if err != nil {
					break
				}

				if client.OggWriter != nil {
					client.OggWriter.WriteRTP(rtpPacket)
					atomic.AddInt64(&client.PacketCount, 1)
				}
				forwardAudio(room, clientID, role, rtpPacket)
			}
		}()
	})

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			candidate := c.ToJSON()
			response := map[string]interface{}{
				"type":      "ice-candidate",
				"candidate": candidate,
			}
			data, _ := json.Marshal(response)
			client.connMu.Lock()
			conn.WriteMessage(websocket.TextMessage, data)
			client.connMu.Unlock()
		}
	})

	// Send join confirmation with all participants
	response := map[string]interface{}{
		"type":         "joined",
		"roomId":       roomID,
		"clientId":     clientID,
		"role":         role,
		"participants": participants,
	}
	data, _ := json.Marshal(response)
	conn.WriteMessage(websocket.TextMessage, data)

	// Notify existing clients about new participant
	room.mu.RLock()
	for id, c := range room.Clients {
		if id != clientID {
			notif := map[string]interface{}{
				"type":     "peer-joined",
				"clientId": clientID,
				"userName": userName,
				"role":     role,
			}
			notifData, _ := json.Marshal(notif)
			c.connMu.Lock()
			c.Conn.WriteMessage(websocket.TextMessage, notifData)
			c.connMu.Unlock()
		}
	}
	room.mu.RUnlock()

	broadcastOnlineUsers()
	log.Printf("[GO-SFU] %s (%s) joined room %s as %s", userName, clientID, roomID, role)
}

func handleEndRoom(msg map[string]interface{}) {
	roomID, _ := msg["roomId"].(string)

	roomsMu.Lock()
	room, exists := rooms[roomID]
	if !exists {
		roomsMu.Unlock()
		return
	}
	delete(rooms, roomID)
	roomsMu.Unlock()

	room.mu.Lock()
	for _, client := range room.Clients {
		if client.OggWriter != nil {
			client.OggWriter.Close()
		}
		if client.PC != nil {
			client.PC.Close()
		}
		// Notify client
		endMsg := map[string]interface{}{
			"type": "room-ended",
		}
		endData, _ := json.Marshal(endMsg)
		client.connMu.Lock()
		client.Conn.WriteMessage(websocket.TextMessage, endData)
		client.connMu.Unlock()

		// Update online status
		onlineUsersMu.Lock()
		if user, exists := onlineUsers[client.ID]; exists {
			user.InCall = false
			user.RoomID = ""
		}
		onlineUsersMu.Unlock()
	}
	room.mu.Unlock()

	// Merge recordings
	go mergeRecordings(roomID)
	broadcastOnlineUsers()
	log.Printf("[GO-SFU] Room ended: %s", roomID)
}

func handleLeaveRoom(msg map[string]interface{}) {
	roomID, _ := msg["roomId"].(string)
	clientID, _ := msg["clientId"].(string)

	roomsMu.Lock()
	room, exists := rooms[roomID]
	roomsMu.Unlock()

	if !exists {
		return
	}

	room.mu.Lock()
	client, exists := room.Clients[clientID]
	if exists {
		if client.OggWriter != nil {
			client.OggWriter.Close()
		}
		if client.PC != nil {
			client.PC.Close()
		}
		delete(room.Clients, clientID)

		// If admin left, end the room
		if room.AdminID == clientID {
			room.mu.Unlock()
			handleEndRoom(map[string]interface{}{"roomId": roomID})
			return
		}
	}
	room.mu.Unlock()

	// Update online status
	onlineUsersMu.Lock()
	if user, exists := onlineUsers[clientID]; exists {
		user.InCall = false
		user.RoomID = ""
	}
	onlineUsersMu.Unlock()

	// Notify others
	room.mu.RLock()
	for _, c := range room.Clients {
		leftMsg := map[string]interface{}{
			"type":     "peer-left",
			"clientId": clientID,
		}
		leftData, _ := json.Marshal(leftMsg)
		c.connMu.Lock()
		c.Conn.WriteMessage(websocket.TextMessage, leftData)
		c.connMu.Unlock()
	}
	room.mu.RUnlock()

	broadcastOnlineUsers()
	log.Printf("[GO-SFU] Client left room: %s from %s", clientID, roomID)
}

// === Audio Forwarding (All-to-All with per-sender tracking) ===

func forwardAudio(room *Room, senderID string, senderRole string, packet *rtp.Packet) {
	room.mu.RLock()
	clients := room.Clients
	room.mu.RUnlock()

	// Each recipient maintains separate sequence/timestamp per sender
	// This prevents packet interleaving when multiple users speak
	for clientID, client := range clients {
		if clientID == senderID {
			continue
		}

		if client.OutputTrack != nil {
			client.outMu.Lock()

			// Initialize per-sender tracking maps if not exists
			if client.senderSeq == nil {
				client.senderSeq = make(map[string]uint16)
				client.senderTs = make(map[string]uint32)
				client.senderSSRC = make(map[string]uint32)
			}

			// Get or create SSRC for this sender
			if _, exists := client.senderSSRC[senderID]; !exists {
				// Use hash of senderID to create unique SSRC
				ssrc := uint32(0)
				for i, c := range senderID {
					ssrc += uint32(c) * uint32(i+1)
				}
				client.senderSSRC[senderID] = ssrc
				client.senderSeq[senderID] = 0
				client.senderTs[senderID] = 0
			}

			// Increment sequence/timestamp for this specific sender
			client.senderSeq[senderID]++
			client.senderTs[senderID] += 960

			newPacket := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    111,
					SequenceNumber: client.senderSeq[senderID],
					Timestamp:      client.senderTs[senderID],
					SSRC:           client.senderSSRC[senderID],
				},
				Payload: packet.Payload,
			}
			client.outMu.Unlock()
			client.OutputTrack.WriteRTP(newPacket)
		}
	}
}

// === WebRTC Signaling ===

func handleOffer(conn *websocket.Conn, msg map[string]interface{}) {
	roomID := msg["roomId"].(string)
	clientID := msg["clientId"].(string)

	roomsMu.Lock()
	room := rooms[roomID]
	roomsMu.Unlock()

	if room == nil {
		return
	}

	room.mu.RLock()
	client := room.Clients[clientID]
	room.mu.RUnlock()

	if client == nil || client.PC == nil {
		return
	}

	sdpData := msg["sdp"].(map[string]interface{})
	sdpString := sdpData["sdp"].(string)

	offer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  sdpString,
	}

	if err := client.PC.SetRemoteDescription(offer); err != nil {
		log.Println("SetRemoteDescription error:", err)
		return
	}

	answer, err := client.PC.CreateAnswer(nil)
	if err != nil {
		log.Println("CreateAnswer error:", err)
		return
	}

	if err := client.PC.SetLocalDescription(answer); err != nil {
		log.Println("SetLocalDescription error:", err)
		return
	}

	response := map[string]interface{}{
		"type": "answer",
		"sdp": map[string]interface{}{
			"type": "answer",
			"sdp":  client.PC.LocalDescription().SDP,
		},
	}
	data, _ := json.Marshal(response)
	client.connMu.Lock()
	conn.WriteMessage(websocket.TextMessage, data)
	client.connMu.Unlock()
}

func handleICECandidate(conn *websocket.Conn, msg map[string]interface{}) {
	roomID, _ := msg["roomId"].(string)
	clientID, _ := msg["clientId"].(string)

	roomsMu.Lock()
	room := rooms[roomID]
	roomsMu.Unlock()

	if room == nil {
		return
	}

	room.mu.RLock()
	client := room.Clients[clientID]
	room.mu.RUnlock()

	if client == nil || client.PC == nil {
		return
	}

	candidateData := msg["candidate"].(map[string]interface{})
	candidate := webrtc.ICECandidateInit{
		Candidate: candidateData["candidate"].(string),
	}
	if sdpMid, ok := candidateData["sdpMid"].(string); ok {
		candidate.SDPMid = &sdpMid
	}
	if sdpMLineIndex, ok := candidateData["sdpMLineIndex"].(float64); ok {
		idx := uint16(sdpMLineIndex)
		candidate.SDPMLineIndex = &idx
	}

	client.PC.AddICECandidate(candidate)
}

func handleRenegotiateAnswer(msg map[string]interface{}) {
	roomID, _ := msg["roomId"].(string)
	clientID, _ := msg["clientId"].(string)

	roomsMu.Lock()
	room := rooms[roomID]
	roomsMu.Unlock()

	if room == nil {
		return
	}

	room.mu.RLock()
	client := room.Clients[clientID]
	room.mu.RUnlock()

	if client == nil || client.PC == nil {
		return
	}

	sdpData := msg["sdp"].(map[string]interface{})
	sdpString := sdpData["sdp"].(string)

	answer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  sdpString,
	}

	if err := client.PC.SetRemoteDescription(answer); err != nil {
		log.Println("Renegotiate SetRemoteDescription error:", err)
	}
}

// === Recording Management ===

func handleListRecordings(w http.ResponseWriter, r *http.Request) {
	recordings := []map[string]interface{}{}

	entries, err := os.ReadDir("recordings")
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"recordings": recordings})
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			roomDir := "recordings/" + entry.Name()
			files, _ := os.ReadDir(roomDir)
			for _, f := range files {
				if strings.HasSuffix(f.Name(), ".ogg") {
					info, _ := f.Info()
					recordings = append(recordings, map[string]interface{}{
						"filename":  f.Name(),
						"size":      info.Size(),
						"createdAt": info.ModTime().Format(time.RFC3339),
						"url":       fmt.Sprintf("/recordings/%s/%s", entry.Name(), f.Name()),
					})
				}
			}
		}
	}

	sort.Slice(recordings, func(i, j int) bool {
		return recordings[i]["createdAt"].(string) > recordings[j]["createdAt"].(string)
	})

	json.NewEncoder(w).Encode(map[string]interface{}{"recordings": recordings})
}

func handleRecordingFile(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/recordings/")

	if r.Method == "DELETE" {
		filePath := "recordings/" + path
		if err := os.Remove(filePath); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	http.ServeFile(w, r, "recordings/"+path)
}

func mergeRecordings(roomID string) {
	metaMu.Lock()
	files := recordingMeta[roomID]
	delete(recordingMeta, roomID)
	metaMu.Unlock()

	if len(files) == 0 {
		return
	}

	log.Printf("[GO-SFU] Merging %d recordings for room %s", len(files), roomID)

	roomDir := fmt.Sprintf("recordings/%s", roomID)
	mergedFile := fmt.Sprintf("%s/merged_%s.ogg", roomDir, roomID)

	if len(files) == 1 {
		os.Rename(files[0].Filename, mergedFile)
		return
	}

	// Sort by delay (earliest first)
	sort.Slice(files, func(i, j int) bool {
		return files[i].DelayMs < files[j].DelayMs
	})

	// Find the minimum delay (this becomes our reference point)
	minDelay := files[0].DelayMs

	// Build ffmpeg command for mixing with proper delay alignment
	args := []string{"-y"} // Overwrite output
	for _, f := range files {
		args = append(args, "-i", f.Filename)
	}

	// Build filter complex with adelay for proper sync
	filterComplex := ""
	var delayedInputs []string

	for i, f := range files {
		// Calculate relative delay from the earliest recording
		relativeDelay := f.DelayMs - minDelay
		inputLabel := fmt.Sprintf("[a%d]", i)

		if relativeDelay > 0 {
			// Add delay to this audio stream (adelay takes milliseconds)
			filterComplex += fmt.Sprintf("[%d:a]adelay=%d|%d%s;", i, relativeDelay, relativeDelay, inputLabel)
		} else {
			// No delay needed for the first/earliest recording
			filterComplex += fmt.Sprintf("[%d:a]acopy%s;", i, inputLabel)
		}
		delayedInputs = append(delayedInputs, inputLabel)
	}

	// Mix all delayed inputs together
	for _, label := range delayedInputs {
		filterComplex += label
	}
	filterComplex += fmt.Sprintf("amix=inputs=%d:duration=longest:dropout_transition=0[out]", len(files))

	args = append(args, "-filter_complex", filterComplex, "-map", "[out]", "-c:a", "libopus", "-b:a", "64k", mergedFile)

	log.Printf("[GO-SFU] Running FFmpeg: ffmpeg %v", args)

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("[GO-SFU] FFmpeg error: %v, output: %s", err, string(output))
		return
	}

	log.Printf("[GO-SFU] Merged recording saved: %s", mergedFile)

	// Clean up individual files
	for _, f := range files {
		os.Remove(f.Filename)
	}
}
