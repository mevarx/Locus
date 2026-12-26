package dev.locus.data

import dev.locus.crypto.KeyStoreManager
import dev.locus.crypto.NoiseIK
import dev.locus.protocol.ActivityEntry
import dev.locus.protocol.ApprovalItem
import dev.locus.protocol.BrowserFrameState
import dev.locus.protocol.ChatMessage
import dev.locus.protocol.LocusUiState
import dev.locus.protocol.PairingQR
import dev.locus.protocol.SecretFormState
import dev.locus.protocol.TakeoverState
import dev.locus.protocol.parseMemoryList
import dev.locus.protocol.parseRoutineList
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString
import org.json.JSONObject
import java.util.Base64
import java.util.concurrent.TimeUnit

/**
 * Stateless WebSocket client for locus.v1 over Noise_IK E2EE.
 * Supports QR TOFU pairing, airplane-mode catch-up via `last_seen_seq`,
 * masked `secret.submit`, on-demand `browser.stream`, and 4-category memories CRUD.
 */
class LocusClient(
    private val keyStore: KeyStoreManager,
    private val okHttp: OkHttpClient = OkHttpClient.Builder()
        .pingInterval(20, TimeUnit.SECONDS)
        .readTimeout(0, TimeUnit.MILLISECONDS)
        .build(),
) {
    private val _state = MutableStateFlow(LocusUiState(lastSeenSeq = keyStore.loadLastSeenSeq()))
    val state: StateFlow<LocusUiState> = _state.asStateFlow()

    @Volatile
    private var webSocket: WebSocket? = null

    @Volatile
    private var session: NoiseIK.NoiseSession? = null

    @Volatile
    private var activeInitiator: NoiseIK.Initiator? = null

    private var currentVmUrl: String? = null
    private var currentVmPubkey: String? = null

    init {
        keyStore.loadPairedVm()?.let { (url, pub, devId) ->
            currentVmUrl = url
            currentVmPubkey = pub
            _state.update {
                it.copy(paired = true, vmEndpoint = url, deviceId = devId)
            }
        }
        instance = this
    }

    fun pairAndConnect(qr: PairingQR, deviceName: String = "Android Phone") {
        currentVmUrl = qr.transport
        currentVmPubkey = qr.vmPubkey
        connectInternal(qr.transport, qr.vmPubkey, deviceName, qr.pairToken)
    }

    fun reconnect() {
        val url = currentVmUrl ?: return
        val pub = currentVmPubkey ?: return
        connectInternal(url, pub, "Android Phone", null)
    }

    fun disconnect() {
        webSocket?.close(1000, "client disconnect")
        webSocket = null
        session = null
        activeInitiator = null
        _state.update { it.copy(connected = false, streamingEnabled = false) }
    }

    private fun connectInternal(
        wsUrl: String,
        vmEdPubB64: String,
        deviceName: String,
        pairToken: String?,
    ) {
        disconnect()
        val id = keyStore.loadOrCreateIdentity()
        val vmEdBytes = Base64.getDecoder().decode(vmEdPubB64)
        val vmXPub = NoiseIK.ed25519PubToX25519(vmEdBytes)
        val initiator = NoiseIK.Initiator(id.x25519Priv, id.x25519Pub, vmXPub)
        activeInitiator = initiator

        val hsPayload = JSONObject().apply {
            put("device_name", deviceName)
            put("ed25519_pubkey", id.pubkeyBase64())
            if (!pairToken.isNullOrBlank()) {
                put("pair_token", pairToken)
            }
        }.toString().toByteArray(Charsets.UTF_8)

        val msg1 = initiator.writeMessage1(hsPayload)
        val req = Request.Builder().url(wsUrl).build()

        webSocket = okHttp.newWebSocket(req, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                webSocket.send(msg1.toByteString())
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                val activeSess = session
                if (activeSess == null) {
                    handleHandshakeMsg2(bytes.toByteArray(), wsUrl, vmEdPubB64)
                    return
                }
                try {
                    val plain = activeSess.decryptFrame(bytes.toByteArray())
                    handleEnvelope(JSONObject(String(plain, Charsets.UTF_8)))
                } catch (e: Exception) {
                    _state.update { it.copy(error = "Decrypt error: ${e.message}") }
                }
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                session = null
                _state.update {
                    it.copy(
                        connected = false,
                        streamingEnabled = false,
                        error = if (reason.isNotBlank() && code != 1000) reason else it.error,
                    )
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                session = null
                _state.update {
                    it.copy(connected = false, streamingEnabled = false, error = t.message ?: "Connection failed")
                }
            }
        })
    }

    private fun handleHandshakeMsg2(msg2: ByteArray, wsUrl: String, vmEdPubB64: String) {
        val init = activeInitiator ?: return
        try {
            val (pt2, newSession) = init.readMessage2(msg2)
            val resp = JSONObject(String(pt2, Charsets.UTF_8))
            if (!resp.optBoolean("ok", false)) {
                _state.update { it.copy(error = resp.optString("error", "Handshake rejected")) }
                disconnect()
                return
            }
            val deviceId = resp.optString("device_id")
            session = newSession
            activeInitiator = null
            keyStore.savePairedVm(wsUrl, vmEdPubB64, deviceId)
            _state.update {
                it.copy(connected = true, paired = true, vmEndpoint = wsUrl, deviceId = deviceId, error = null)
            }
            requestSync()
            refreshLists()
        } catch (e: Exception) {
            _state.update { it.copy(error = "Noise handshake failed: ${e.message}") }
            disconnect()
        }
    }

    fun send(kind: String, payload: JSONObject = JSONObject()) {
        val sess = session ?: return
        val ws = webSocket ?: return
        val frame = JSONObject().apply {
            put("kind", kind)
            put("payload", payload)
        }.toString().toByteArray(Charsets.UTF_8)
        val ct = sess.encryptFrame(frame)
        ws.send(ct.toByteString())
    }

    fun requestSync() {
        val st = _state.value
        send("sync.request", JSONObject().apply {
            put("last_seen_seq", st.lastSeenSeq)
            put("thread_id", st.threadId)
        })
    }

    fun refreshLists() {
        send("memory.list", JSONObject())
        send("routine.list", JSONObject())
    }

    fun sendChat(text: String) {
        val trimmed = text.trim()
        if (trimmed.isEmpty()) return
        val st = _state.value
        _state.update {
            it.copy(messages = it.messages + ChatMessage("local-${System.nanoTime()}", st.threadId, "user", trimmed))
        }
        send("chat.send", JSONObject().apply {
            put("thread_id", st.threadId)
            put("bot_id", st.activeBotId)
            put("text", trimmed)
        })
    }

    fun decideApproval(approvalId: String, decision: String) {
        send("approval.decide", JSONObject().apply {
            put("approval_id", approvalId)
            put("decision", decision)
        })
    }

    fun setStreaming(enabled: Boolean) {
        val taskId = _state.value.takeover?.taskId ?: ""
        send("browser.stream", JSONObject().apply {
            put("enabled", enabled)
            put("task_id", taskId)
        })
        _state.update { it.copy(streamingEnabled = enabled) }
    }

    fun sendBrowserInput(type: String, x: Double = 0.5, y: Double = 0.5, text: String = "") {
        send("browser.input", JSONObject().apply {
            put("type", type)
            put("x", x)
            put("y", y)
            if (text.isNotEmpty()) put("text", text)
        })
    }

    // Secret value is sent directly inside E2EE tunnel and never stored in UI state/logs.
    fun submitSecret(formId: String, value: String) {
        send("secret.submit", JSONObject().apply {
            put("form_id", formId)
            put("value", value)
        })
        _state.update { it.copy(secretForm = null) }
    }

    fun resumeTakeover(taskId: String) {
        send("takeover.resume", JSONObject().apply { put("task_id", taskId) })
        _state.update { it.copy(takeover = null, secretForm = null) }
    }

    fun upsertMemory(scope: String, category: String, key: String, value: String) {
        send("memory.upsert", JSONObject().apply {
            put("scope", scope)
            put("category", category)
            put("key", key)
            put("value", value)
        })
    }

    fun deleteMemory(id: String) {
        send("memory.delete", JSONObject().apply { put("id", id) })
    }

    fun runRoutine(routineId: String) {
        send("routine.run", JSONObject().apply { put("routine_id", routineId) })
    }

    private fun recordSeq(seq: Long) {
        if (seq > _state.value.lastSeenSeq) {
            keyStore.saveLastSeenSeq(seq)
            _state.update { it.copy(lastSeenSeq = seq) }
        }
    }

    private fun handleEnvelope(env: JSONObject) {
        val seq = env.optLong("seq", 0L)
        val kind = env.optString("kind")
        val payload = env.optJSONObject("payload") ?: JSONObject()
        recordSeq(seq)

        when (kind) {
            "sync.catchup" -> {
                val catchupSeq = payload.optLong("last_seen_seq", seq)
                recordSeq(catchupSeq)
                val msgs = mutableListOf<ChatMessage>()
                payload.optJSONArray("messages")?.let { arr ->
                    for (i in 0 until arr.length()) {
                        val o = arr.getJSONObject(i)
                        msgs.add(
                            ChatMessage(
                                o.optString("id"),
                                o.optString("thread_id"),
                                o.optString("role"),
                                o.optString("content"),
                            )
                        )
                    }
                }
                val apprs = mutableListOf<ApprovalItem>()
                payload.optJSONArray("pending_approvals")?.let { arr ->
                    for (i in 0 until arr.length()) {
                        val o = arr.getJSONObject(i)
                        apprs.add(
                            ApprovalItem(
                                id = o.optString("id"),
                                taskId = o.optString("task_id"),
                                stepIndex = o.optInt("step_index", 0),
                                toolName = o.optString("tool_name"),
                                argsJson = o.optString("args_json", "{}"),
                                tainted = o.optBoolean("tainted", false),
                                reviewVerdict = o.optString("review_verdict").takeIf { it.isNotBlank() && it != "null" },
                                reviewNote = o.optString("review_note").takeIf { it.isNotBlank() && it != "null" },
                            )
                        )
                    }
                }
                val acts = mutableListOf<ActivityEntry>()
                payload.optJSONArray("events")?.let { arr ->
                    for (i in 0 until arr.length()) {
                        val ev = arr.getJSONObject(i)
                        val evKind = ev.optString("kind")
                        acts.add(
                            ActivityEntry(
                                seq = ev.optLong("seq"),
                                kind = evKind,
                                summary = ev.optJSONObject("payload")?.toString() ?: "",
                                isAlert = evKind == "routine.degraded" || evKind == "briefings",
                            )
                        )
                    }
                }
                _state.update {
                    it.copy(
                        messages = if (msgs.isNotEmpty()) msgs else it.messages,
                        approvals = apprs,
                        activities = (it.activities + acts).distinctBy { e -> e.seq }.takeLast(120),
                    )
                }
            }

            "chat.chunk" -> {
                if (payload.optBoolean("done", true)) {
                    val text = payload.optString("text")
                    if (text.isNotEmpty()) {
                        _state.update {
                            it.copy(
                                messages = it.messages + ChatMessage(
                                    id = "asst-$seq",
                                    threadId = payload.optString("thread_id", it.threadId),
                                    role = "assistant",
                                    content = text,
                                )
                            )
                        }
                    }
                }
            }

            "approval.request" -> {
                val item = ApprovalItem(
                    id = payload.optString("approval_id"),
                    taskId = payload.optString("task_id"),
                    stepIndex = payload.optInt("step_index", 0),
                    toolName = payload.optString("tool_name"),
                    argsJson = payload.optJSONObject("args")?.toString() ?: "{}",
                    tainted = payload.optBoolean("tainted", false),
                    reviewVerdict = payload.optString("review_verdict").takeIf { it.isNotBlank() && it != "null" },
                    reviewNote = payload.optString("review_note").takeIf { it.isNotBlank() && it != "null" },
                    diffStat = payload.optString("diff_stat").takeIf { it.isNotBlank() },
                )
                _state.update { st ->
                    val next = st.approvals.filterNot { it.id == item.id } + item
                    st.copy(approvals = next)
                }
            }

            "approval.decided" -> {
                val id = payload.optString("approval_id")
                _state.update { st -> st.copy(approvals = st.approvals.filterNot { it.id == id }) }
            }

            "takeover.request" -> {
                _state.update {
                    it.copy(
                        takeover = TakeoverState(
                            taskId = payload.optString("task_id"),
                            reason = payload.optString("reason"),
                            url = payload.optString("url"),
                        )
                    )
                }
            }

            "secret.form" -> {
                _state.update {
                    it.copy(
                        secretForm = SecretFormState(
                            formId = payload.optString("form_id"),
                            taskId = payload.optString("task_id"),
                            label = payload.optString("label", "Secret"),
                        )
                    )
                }
            }

            "browser.frame" -> {
                _state.update {
                    it.copy(
                        browserFrame = BrowserFrameState(
                            url = payload.optString("url"),
                            jpegBase64 = payload.optString("jpeg_base64"),
                            width = payload.optInt("width", 1280),
                            height = payload.optInt("height", 720),
                        )
                    )
                }
            }

            "memory.list" -> {
                _state.update { it.copy(memories = parseMemoryList(payload.optJSONArray("memories"))) }
            }

            "memory.upserted", "memory.deleted" -> {
                send("memory.list", JSONObject())
            }

            "routine.list" -> {
                _state.update { it.copy(routines = parseRoutineList(payload.optJSONArray("routines"))) }
            }

            "routine.run.ok" -> {
                send("routine.list", JSONObject())
            }

            "task.state", "step.event", "briefings", "routine.degraded", "routine.update", "bot.handoff" -> {
                _state.update {
                    val entry = ActivityEntry(
                        seq = seq,
                        kind = kind,
                        summary = payload.toString(),
                        isAlert = kind == "routine.degraded" || kind == "briefings",
                    )
                    it.copy(activities = (it.activities + entry).takeLast(120))
                }
            }

            "error" -> {
                _state.update { it.copy(error = payload.optString("error", "Unknown error")) }
            }
        }
    }

    companion object {
        @Volatile
        var instance: LocusClient? = null
    }
}
