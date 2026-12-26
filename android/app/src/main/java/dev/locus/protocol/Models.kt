package dev.locus.protocol

import org.json.JSONArray
import org.json.JSONObject

data class PairingQR(
    val v: String,
    val transport: String,
    val vmPubkey: String,
    val pairToken: String,
) {
    companion object {
        fun parse(rawJson: String): PairingQR {
            val obj = JSONObject(rawJson.trim())
            val v = obj.optString("v")
            require(v == "locus.v1") { "Unsupported protocol version: $v" }
            val transport = obj.getString("transport")
            require(transport.startsWith("wss://") || transport.startsWith("ws://")) {
                "Invalid transport URL: $transport"
            }
            val vmPubkey = obj.getString("vm_pubkey")
            val pairToken = obj.getString("pair_token")
            require(vmPubkey.isNotBlank() && pairToken.isNotBlank()) { "Missing pairing key or token" }
            return PairingQR(v = v, transport = transport, vmPubkey = vmPubkey, pairToken = pairToken)
        }
    }
}

data class ChatMessage(
    val id: String,
    val threadId: String,
    val role: String,
    val content: String,
)

data class ApprovalItem(
    val id: String,
    val taskId: String,
    val stepIndex: Int,
    val toolName: String,
    val argsJson: String,
    val tainted: Boolean,
    val reviewVerdict: String? = null,
    val reviewNote: String? = null,
    val diffStat: String? = null,
)

data class TakeoverState(
    val taskId: String,
    val reason: String,
    val url: String,
)

data class SecretFormState(
    val formId: String,
    val taskId: String,
    val label: String,
)

data class BrowserFrameState(
    val url: String,
    val jpegBase64: String,
    val width: Int,
    val height: Int,
)

data class ActivityEntry(
    val seq: Long,
    val kind: String,
    val summary: String,
    val isAlert: Boolean = false,
)

data class MemoryEntry(
    val id: String,
    val scope: String,
    val category: String,
    val key: String,
    val value: String,
)

data class RoutineEntry(
    val id: String,
    val botId: String,
    val triggerType: String,
    val scheduleExpr: String,
    val consecutiveZeroInputs: Int,
    val enabled: Boolean,
)

data class LocusUiState(
    val connected: Boolean = false,
    val paired: Boolean = false,
    val vmEndpoint: String = "",
    val deviceId: String = "",
    val threadId: String = "default",
    val activeBotId: String = "bot-default",
    val lastSeenSeq: Long = 0L,
    val streamingEnabled: Boolean = false,
    val messages: List<ChatMessage> = emptyList(),
    val approvals: List<ApprovalItem> = emptyList(),
    val takeover: TakeoverState? = null,
    val secretForm: SecretFormState? = null,
    val browserFrame: BrowserFrameState? = null,
    val activities: List<ActivityEntry> = emptyList(),
    val memories: List<MemoryEntry> = emptyList(),
    val routines: List<RoutineEntry> = emptyList(),
    val error: String? = null,
)

fun parseMemoryList(arr: JSONArray?): List<MemoryEntry> {
    if (arr == null) return emptyList()
    val out = ArrayList<MemoryEntry>(arr.length())
    for (i in 0 until arr.length()) {
        val o = arr.getJSONObject(i)
        out.add(
            MemoryEntry(
                id = o.optString("id"),
                scope = o.optString("scope"),
                category = o.optString("category"),
                key = o.optString("key"),
                value = o.optString("value"),
            )
        )
    }
    return out
}

fun parseRoutineList(arr: JSONArray?): List<RoutineEntry> {
    if (arr == null) return emptyList()
    val out = ArrayList<RoutineEntry>(arr.length())
    for (i in 0 until arr.length()) {
        val o = arr.getJSONObject(i)
        out.add(
            RoutineEntry(
                id = o.optString("id"),
                botId = o.optString("bot_id"),
                triggerType = o.optString("trigger_type"),
                scheduleExpr = o.optString("schedule_expr"),
                consecutiveZeroInputs = o.optInt("consecutive_zero_inputs", 0),
                enabled = o.optBoolean("enabled", true),
            )
        )
    }
    return out
}
