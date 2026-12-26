package dev.locus.ui

import android.graphics.BitmapFactory
import android.util.Base64
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Chat
import androidx.compose.material.icons.filled.Memory
import androidx.compose.material.icons.filled.NotificationsActive
import androidx.compose.material.icons.filled.VerifiedUser
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import dev.locus.data.LocusClient
import dev.locus.protocol.ApprovalItem
import dev.locus.protocol.LocusUiState
import dev.locus.protocol.PairingQR

private enum class LocusTab(val label: String) {
    Threads("Threads"),
    Actions("Actions"),
    Activity("Activity"),
    Memory("Memory"),
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun LocusApp(client: LocusClient) {
    val state by client.state.collectAsState()
    var activeTab by remember { mutableStateOf(LocusTab.Threads) }
    var showPairDialog by remember { mutableStateOf(!state.paired) }

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text("Locus", fontWeight = FontWeight.Bold)
                        Spacer(Modifier.width(8.dp))
                        val dotColor = if (state.connected) Color(0xFF34D399) else Color(0xFFF87171)
                        Box(
                            Modifier
                                .size(10.dp)
                                .background(dotColor, RoundedCornerShape(50))
                        )
                        Spacer(Modifier.width(6.dp))
                        Text(
                            text = if (state.connected) "E2EE · #${state.lastSeenSeq}" else "Offline",
                            style = MaterialTheme.typography.labelMedium,
                        )
                    }
                },
                actions = {
                    TextButton(onClick = { showPairDialog = true }) { Text("Pair") }
                    if (state.paired) {
                        TextButton(onClick = {
                            if (state.connected) client.requestSync() else client.reconnect()
                        }) { Text(if (state.connected) "Sync" else "Connect") }
                    }
                }
            )
        },
        bottomBar = {
            NavigationBar {
                LocusTab.values().forEach { tab ->
                    val badgeCount = if (tab == LocusTab.Actions) state.approvals.size + (if (state.takeover != null) 1 else 0) else 0
                    val icon = when (tab) {
                        LocusTab.Threads -> Icons.Default.Chat
                        LocusTab.Actions -> Icons.Default.VerifiedUser
                        LocusTab.Activity -> Icons.Default.NotificationsActive
                        LocusTab.Memory -> Icons.Default.Memory
                    }
                    NavigationBarItem(
                        selected = activeTab == tab,
                        onClick = { activeTab = tab },
                        icon = {
                            if (badgeCount > 0) {
                                BadgedBox(badge = { Badge { Text("$badgeCount") } }) {
                                    Icon(icon, contentDescription = tab.label)
                                }
                            } else {
                                Icon(icon, contentDescription = tab.label)
                            }
                        },
                        label = { Text(tab.label) },
                    )
                }
            }
        }
    ) { padding ->
        Column(
            modifier = Modifier
                .padding(padding)
                .fillMaxSize()
                .background(MaterialTheme.colorScheme.background)
        ) {
            state.error?.let { err ->
                Surface(
                    color = MaterialTheme.colorScheme.error.copy(alpha = 0.16f),
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Text(
                        text = err,
                        color = MaterialTheme.colorScheme.error,
                        style = MaterialTheme.typography.bodySmall,
                        modifier = Modifier.padding(horizontal = 12.dp, vertical = 6.dp)
                    )
                }
            }

            when (activeTab) {
                LocusTab.Threads -> ThreadsView(state, onSend = { client.sendChat(it) })
                LocusTab.Actions -> ActionQueueView(state, client)
                LocusTab.Activity -> ActivityBriefingsView(state)
                LocusTab.Memory -> MemoryAndVmsView(state, client, onOpenPair = { showPairDialog = true })
            }
        }
    }

    if (showPairDialog) {
        PairingDialog(
            onDismiss = { showPairDialog = false },
            onPair = { rawJson ->
                val qr = PairingQR.parse(rawJson)
                client.pairAndConnect(qr)
                showPairDialog = false
            }
        )
    }
}

@Composable
private fun ThreadsView(state: LocusUiState, onSend: (String) -> Unit) {
    var draft by remember { mutableStateOf("") }
    Column(Modifier.fillMaxSize()) {
        LazyColumn(
            modifier = Modifier
                .weight(1f)
                .fillMaxWidth()
                .padding(12.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            if (state.messages.isEmpty()) {
                item {
                    Text(
                        "No messages yet. Pair with a VM via `locus pair` and send a task.",
                        style = MaterialTheme.typography.bodyMedium,
                        color = Color.Gray,
                    )
                }
            }
            items(state.messages, key = { it.id }) { msg ->
                val isUser = msg.role == "user"
                Surface(
                    color = if (isUser) MaterialTheme.colorScheme.primary.copy(alpha = 0.18f) else MaterialTheme.colorScheme.surface,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth(),
                ) {
                    Column(Modifier.padding(12.dp)) {
                        Text(msg.role.uppercase(), style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.primary)
                        Spacer(Modifier.height(4.dp))
                        Text(msg.content, style = MaterialTheme.typography.bodyMedium)
                    }
                }
            }
        }
        Row(
            Modifier
                .fillMaxWidth()
                .padding(12.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            OutlinedTextField(
                value = draft,
                onValueChange = { draft = it },
                placeholder = { Text("Ask Locus…") },
                modifier = Modifier.weight(1f),
                singleLine = true,
            )
            Spacer(Modifier.width(8.dp))
            Button(
                onClick = {
                    if (draft.isNotBlank()) {
                        onSend(draft)
                        draft = ""
                    }
                },
                enabled = state.connected && draft.isNotBlank(),
            ) {
                Text("Send")
            }
        }
    }
}

@Composable
private fun ActionQueueView(state: LocusUiState, client: LocusClient) {
    LazyColumn(
        modifier = Modifier
            .fillMaxSize()
            .padding(12.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        state.takeover?.let { takeover ->
            item {
                Card(modifier = Modifier.fillMaxWidth()) {
                    Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        Text("Browser Take-Over (${takeover.reason})", fontWeight = FontWeight.Bold, color = MaterialTheme.colorScheme.tertiary)
                        Text(takeover.url, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
                        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                            Button(onClick = { client.setStreaming(!state.streamingEnabled) }) {
                                Text(if (state.streamingEnabled) "Stop Stream (0 FPS)" else "Live Stream")
                            }
                            OutlinedButton(onClick = { client.resumeTakeover(takeover.taskId) }) {
                                Text("Resume Task")
                            }
                        }

                        state.browserFrame?.let { frame ->
                            val bmp = remember(frame.jpegBase64) {
                                runCatching {
                                    val bytes = Base64.decode(frame.jpegBase64, Base64.DEFAULT)
                                    BitmapFactory.decodeByteArray(bytes, 0, bytes.size)?.asImageBitmap()
                                }.getOrNull()
                            }
                            if (bmp != null) {
                                Image(
                                    bitmap = bmp,
                                    contentDescription = "Camoucat Live Frame",
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .aspectRatio(16f / 9f)
                                        .pointerInput(Unit) {
                                            detectTapGestures { offset ->
                                                val nx = (offset.x / size.width.toFloat()).coerceIn(0f, 1f)
                                                val ny = (offset.y / size.height.toFloat()).coerceIn(0f, 1f)
                                                client.sendBrowserInput("tap", nx.toDouble(), ny.toDouble())
                                            }
                                        }
                                )
                            }
                        }

                        state.secretForm?.let { form ->
                            var secretVal by remember(form.formId) { mutableStateOf("") }
                            OutlinedTextField(
                                value = secretVal,
                                onValueChange = { secretVal = it },
                                label = { Text(form.label) },
                                visualTransformation = PasswordVisualTransformation(),
                                singleLine = true,
                                modifier = Modifier.fillMaxWidth(),
                            )
                            Button(
                                onClick = {
                                    client.submitSecret(form.formId, secretVal)
                                    secretVal = ""
                                },
                                enabled = secretVal.isNotEmpty(),
                            ) {
                                Text("Submit Masked Secret")
                            }
                        }
                    }
                }
            }
        }

        if (state.approvals.isEmpty() && state.takeover == null) {
            item {
                Text("Action queue is empty.", color = Color.Gray, style = MaterialTheme.typography.bodyMedium)
            }
        }

        items(state.approvals, key = { it.id }) { ap ->
            ApprovalCard(ap = ap, onDecision = { d -> client.decideApproval(ap.id, d) })
        }
    }
}

@Composable
private fun ApprovalCard(ap: ApprovalItem, onDecision: (String) -> Unit) {
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(ap.toolName, fontWeight = FontWeight.Bold, style = MaterialTheme.typography.titleMedium)
                if (ap.tainted) {
                    Text(
                        "TAINTED",
                        color = MaterialTheme.colorScheme.error,
                        style = MaterialTheme.typography.labelSmall,
                        fontWeight = FontWeight.Bold,
                    )
                }
                ap.reviewVerdict?.let { v ->
                    Text(v, color = MaterialTheme.colorScheme.tertiary, style = MaterialTheme.typography.labelSmall)
                }
            }
            ap.reviewNote?.let { Text(it, style = MaterialTheme.typography.bodySmall) }
            ap.diffStat?.let {
                Text(it, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.labelSmall)
            }
            Text(ap.argsJson, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = { onDecision("allow_once") }) { Text("Allow Once") }
                OutlinedButton(onClick = { onDecision("always_allow") }) { Text("Always Allow") }
                TextButton(onClick = { onDecision("reject") }) {
                    Text("Reject", color = MaterialTheme.colorScheme.error)
                }
            }
        }
    }
}

@Composable
private fun ActivityBriefingsView(state: LocusUiState) {
    LazyColumn(
        modifier = Modifier
            .fillMaxSize()
            .padding(12.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        if (state.activities.isEmpty()) {
            item { Text("No activity or briefings yet.", color = Color.Gray) }
        }
        items(state.activities.asReversed(), key = { "${it.seq}-${it.kind}" }) { act ->
            Surface(
                color = if (act.isAlert) MaterialTheme.colorScheme.tertiary.copy(alpha = 0.16f) else MaterialTheme.colorScheme.surface,
                shape = RoundedCornerShape(10.dp),
                modifier = Modifier.fillMaxWidth(),
            ) {
                Column(Modifier.padding(10.dp)) {
                    Text("#${act.seq} · ${act.kind}", fontWeight = FontWeight.Bold, style = MaterialTheme.typography.labelMedium)
                    Text(act.summary, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
                }
            }
        }
    }
}

@Composable
private fun MemoryAndVmsView(state: LocusUiState, client: LocusClient, onOpenPair: () -> Unit) {
    var key by remember { mutableStateOf("") }
    var value by remember { mutableStateOf("") }
    var category by remember { mutableStateOf("fact") }

    LazyColumn(
        modifier = Modifier
            .fillMaxSize()
            .padding(12.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        item {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    Text("Paired VM", fontWeight = FontWeight.Bold)
                    Text(state.vmEndpoint.ifBlank { "Not paired" }, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
                    Text("Device: ${state.deviceId.ifBlank { "-" }}", style = MaterialTheme.typography.labelSmall)
                    TextButton(onClick = onOpenPair) { Text("Pair New VM via QR JSON") }
                }
            }
        }

        item {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text("Add Memory (preference | fact | playbook | correction)", fontWeight = FontWeight.Bold, style = MaterialTheme.typography.titleSmall)
                    Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        listOf("preference", "fact", "playbook", "correction").forEach { cat ->
                            FilterChip(selected = category == cat, onClick = { category = cat }, label = { Text(cat) })
                        }
                    }
                    OutlinedTextField(value = key, onValueChange = { key = it }, label = { Text("Key") }, singleLine = true, modifier = Modifier.fillMaxWidth())
                    OutlinedTextField(value = value, onValueChange = { value = it }, label = { Text("Value") }, modifier = Modifier.fillMaxWidth())
                    Button(
                        onClick = {
                            if (key.isNotBlank() && value.isNotBlank()) {
                                client.upsertMemory("global", category, key.trim(), value.trim())
                                key = ""
                                value = ""
                            }
                        },
                        enabled = state.connected,
                    ) { Text("Save Memory") }
                }
            }
        }

        items(state.memories, key = { it.id }) { m ->
            Surface(color = MaterialTheme.colorScheme.surface, shape = RoundedCornerShape(10.dp), modifier = Modifier.fillMaxWidth()) {
                Row(Modifier.padding(10.dp), verticalAlignment = Alignment.CenterVertically) {
                    Column(Modifier.weight(1f)) {
                        Text("[${m.category}] ${m.key}", fontWeight = FontWeight.Bold, style = MaterialTheme.typography.labelMedium)
                        Text(m.value, style = MaterialTheme.typography.bodySmall)
                    }
                    TextButton(onClick = { client.deleteMemory(m.id) }) { Text("Delete", color = MaterialTheme.colorScheme.error) }
                }
            }
        }

        if (state.routines.isNotEmpty()) {
            item { Text("Routines", fontWeight = FontWeight.Bold, style = MaterialTheme.typography.titleSmall) }
            items(state.routines, key = { it.id }) { rt ->
                Surface(color = MaterialTheme.colorScheme.surface, shape = RoundedCornerShape(10.dp), modifier = Modifier.fillMaxWidth()) {
                    Row(Modifier.padding(10.dp), verticalAlignment = Alignment.CenterVertically) {
                        Column(Modifier.weight(1f)) {
                            Text("${rt.triggerType} · ${rt.scheduleExpr}", fontWeight = FontWeight.Bold, style = MaterialTheme.typography.labelMedium)
                            Text("zero_inputs=${rt.consecutiveZeroInputs} enabled=${rt.enabled}", style = MaterialTheme.typography.labelSmall)
                        }
                        OutlinedButton(onClick = { client.runRoutine(rt.id) }) { Text("Run") }
                    }
                }
            }
        }
    }
}

@Composable
private fun PairingDialog(onDismiss: () -> Unit, onPair: (String) -> Unit) {
    var qrJson by remember { mutableStateOf("") }
    var parseError by remember { mutableStateOf<String?>(null) }

    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Pair with Locus VM") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text("Run `locus pair` on your VM and paste or scan the QR JSON payload:", style = MaterialTheme.typography.bodySmall)
                OutlinedTextField(
                    value = qrJson,
                    onValueChange = { qrJson = it; parseError = null },
                    label = { Text("QR JSON") },
                    minLines = 4,
                    modifier = Modifier.fillMaxWidth(),
                )
                parseError?.let { Text(it, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.labelSmall) }
            }
        },
        confirmButton = {
            Button(onClick = {
                try {
                    onPair(qrJson)
                } catch (e: Exception) {
                    parseError = e.message ?: "Invalid QR JSON"
                }
            }) { Text("Pair E2EE") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } }
    )
}
