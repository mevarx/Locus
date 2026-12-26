package dev.locus.ui

import android.graphics.BitmapFactory
import android.util.Base64
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.tween
import androidx.compose.animation.expandVertically
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.scaleIn
import androidx.compose.animation.shrinkVertically
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Chat
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.automirrored.outlined.Chat
import androidx.compose.material.icons.filled.Memory
import androidx.compose.material.icons.filled.Notifications
import androidx.compose.material.icons.filled.VerifiedUser
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.DeleteOutline
import androidx.compose.material.icons.outlined.ErrorOutline
import androidx.compose.material.icons.outlined.Key
import androidx.compose.material.icons.outlined.Link
import androidx.compose.material.icons.outlined.Lock
import androidx.compose.material.icons.outlined.Memory
import androidx.compose.material.icons.outlined.Notifications
import androidx.compose.material.icons.outlined.PlayArrow
import androidx.compose.material.icons.outlined.QrCode2
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material.icons.outlined.Shield
import androidx.compose.material.icons.outlined.StopCircle
import androidx.compose.material.icons.outlined.VerifiedUser
import androidx.compose.material.icons.outlined.Videocam
import androidx.compose.material.icons.outlined.WarningAmber
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.tooling.preview.Preview
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.locus.data.LocusClient
import dev.locus.protocol.ActivityEntry
import dev.locus.protocol.ApprovalItem
import dev.locus.protocol.ChatMessage
import dev.locus.protocol.LocusUiState
import dev.locus.protocol.MemoryEntry
import dev.locus.protocol.PairingQR
import dev.locus.protocol.RoutineEntry

private enum class LocusTab(
    val label: String,
    val selectedIcon: ImageVector,
    val unselectedIcon: ImageVector,
) {
    Threads("Threads", Icons.AutoMirrored.Filled.Chat, Icons.AutoMirrored.Outlined.Chat),
    Actions("Actions", Icons.Filled.VerifiedUser, Icons.Outlined.VerifiedUser),
    Activity("Activity", Icons.Filled.Notifications, Icons.Outlined.Notifications),
    Memory("Memory", Icons.Filled.Memory, Icons.Outlined.Memory),
}

@Composable
fun LocusApp(client: LocusClient) {
    val state by client.state.collectAsState()
    var activeTab by remember { mutableStateOf(LocusTab.Threads) }
    var showPairDialog by remember { mutableStateOf(false) }

    LocusAppShell(
        state = state,
        activeTab = activeTab,
        onSelectTab = { activeTab = it },
        onOpenPair = { showPairDialog = true },
        onSyncOrReconnect = {
            if (state.connected) client.requestSync() else client.reconnect()
        },
        onSendChat = { client.sendChat(it) },
        onDecideApproval = { id, decision -> client.decideApproval(id, decision) },
        onToggleStream = { client.setStreaming(!state.streamingEnabled) },
        onResumeTakeover = { client.resumeTakeover(it) },
        onBrowserTap = { x, y -> client.sendBrowserInput("tap", x, y) },
        onSubmitSecret = { formId, value -> client.submitSecret(formId, value) },
        onSaveMemory = { cat, k, v -> client.upsertMemory("global", cat, k, v) },
        onDeleteMemory = { client.deleteMemory(it) },
        onRunRoutine = { client.runRoutine(it) },
    )

    if (showPairDialog) {
        PairingDialog(
            onDismiss = { showPairDialog = false },
            onPair = { rawJson ->
                val qr = PairingQR.parse(rawJson)
                client.pairAndConnect(qr)
                showPairDialog = false
            },
        )
    }
}

@Composable
private fun LocusAppShell(
    state: LocusUiState,
    activeTab: LocusTab,
    onSelectTab: (LocusTab) -> Unit,
    onOpenPair: () -> Unit,
    onSyncOrReconnect: () -> Unit,
    onSendChat: (String) -> Unit,
    onDecideApproval: (String, String) -> Unit,
    onToggleStream: () -> Unit,
    onResumeTakeover: (String) -> Unit,
    onBrowserTap: (Double, Double) -> Unit,
    onSubmitSecret: (String, String) -> Unit,
    onSaveMemory: (String, String, String) -> Unit,
    onDeleteMemory: (String) -> Unit,
    onRunRoutine: (String) -> Unit,
) {
    val colors = LocusTheme.colors
    val actionBadgeCount = state.approvals.size + (if (state.takeover != null) 1 else 0)

    Scaffold(
        containerColor = colors.canvas,
        contentWindowInsets = WindowInsets(0, 0, 0, 0),
        topBar = {
            LocusTopHeader(
                connected = state.connected,
                paired = state.paired,
                lastSeenSeq = state.lastSeenSeq,
                onOpenPair = onOpenPair,
                onSyncOrReconnect = onSyncOrReconnect,
            )
        },
        bottomBar = {
            LocusBottomNav(
                activeTab = activeTab,
                actionBadgeCount = actionBadgeCount,
                onSelectTab = onSelectTab,
            )
        },
    ) { padding ->
        Column(
            modifier = Modifier
                .padding(padding)
                .fillMaxSize()
                .background(colors.canvas),
        ) {
            AnimatedVisibility(
                visible = state.error != null,
                enter = fadeIn(tween(180)) + expandVertically(tween(180)),
                exit = fadeOut(tween(140)) + shrinkVertically(tween(140)),
            ) {
                state.error?.let { err ->
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .background(colors.dangerSubtle)
                            .border(BorderStroke(1.dp, colors.dangerBorder))
                            .padding(horizontal = 16.dp, vertical = 10.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(10.dp),
                    ) {
                        Icon(
                            imageVector = Icons.Outlined.ErrorOutline,
                            contentDescription = null,
                            tint = colors.danger,
                            modifier = Modifier.size(18.dp),
                        )
                        Text(
                            text = err,
                            color = colors.danger,
                            style = MaterialTheme.typography.bodySmall,
                        )
                    }
                }
            }

            AnimatedContent(
                targetState = activeTab,
                transitionSpec = {
                    (fadeIn(tween(180, easing = FastOutSlowInEasing)) +
                        scaleIn(initialScale = 0.985f, animationSpec = tween(180, easing = FastOutSlowInEasing)))
                        .togetherWith(fadeOut(tween(120, easing = FastOutSlowInEasing)))
                },
                modifier = Modifier.weight(1f),
                label = "tabTransition",
            ) { tab ->
                when (tab) {
                    LocusTab.Threads -> ThreadsView(
                        state = state,
                        onSend = onSendChat,
                        onOpenPair = onOpenPair,
                    )
                    LocusTab.Actions -> ActionQueueView(
                        state = state,
                        onDecideApproval = onDecideApproval,
                        onToggleStream = onToggleStream,
                        onResumeTakeover = onResumeTakeover,
                        onBrowserTap = onBrowserTap,
                        onSubmitSecret = onSubmitSecret,
                    )
                    LocusTab.Activity -> ActivityBriefingsView(state = state)
                    LocusTab.Memory -> MemoryAndVmsView(
                        state = state,
                        onOpenPair = onOpenPair,
                        onSaveMemory = onSaveMemory,
                        onDeleteMemory = onDeleteMemory,
                        onRunRoutine = onRunRoutine,
                    )
                }
            }
        }
    }
}

@Composable
private fun LocusTopHeader(
    connected: Boolean,
    paired: Boolean,
    lastSeenSeq: Long,
    onOpenPair: () -> Unit,
    onSyncOrReconnect: () -> Unit,
) {
    val colors = LocusTheme.colors
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .background(colors.canvas)
            .windowInsetsPadding(WindowInsets.statusBars),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .height(60.dp)
                .padding(horizontal = 16.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LocusEmblem(size = 32.dp, cornerRadius = 9.dp)
            Spacer(Modifier.width(10.dp))
            Text(
                text = "Locus",
                style = MaterialTheme.typography.titleLarge,
                color = colors.textPrimary,
            )
            Spacer(Modifier.width(10.dp))
            if (connected) {
                LocusStatusPill(
                    label = "Encrypted",
                    icon = Icons.Outlined.Lock,
                    tint = colors.accent,
                    background = colors.accentSubtle,
                    border = colors.accentBorder,
                    tabularSuffix = "#$lastSeenSeq",
                )
            } else {
                LocusStatusPill(
                    label = "Offline",
                    icon = Icons.Outlined.CloudOff,
                    tint = colors.textSecondary,
                    background = colors.surface,
                    border = colors.borderSubtle,
                )
            }

            Spacer(Modifier.weight(1f))

            if (paired) {
                HeaderActionButton(
                    icon = Icons.Outlined.Refresh,
                    contentDescription = if (connected) "Sync" else "Reconnect",
                    onClick = onSyncOrReconnect,
                )
                Spacer(Modifier.width(4.dp))
            }
            HeaderActionButton(
                icon = Icons.Outlined.QrCode2,
                contentDescription = "Pair with VM",
                onClick = onOpenPair,
            )
        }
        HorizontalDivider(thickness = 1.dp, color = colors.borderSubtle)
    }
}

@Composable
private fun HeaderActionButton(
    icon: ImageVector,
    contentDescription: String,
    onClick: () -> Unit,
) {
    val interactionSource = remember { MutableInteractionSource() }
    val colors = LocusTheme.colors
    Box(
        modifier = Modifier
            .size(40.dp)
            .pressScale(interactionSource, pressedScale = 0.94f)
            .clip(RoundedCornerShape(11.dp))
            .background(colors.surface)
            .border(1.dp, colors.borderSubtle, RoundedCornerShape(11.dp))
            .clickable(
                interactionSource = interactionSource,
                indication = null,
                onClick = onClick,
            ),
        contentAlignment = Alignment.Center,
    ) {
        Icon(
            imageVector = icon,
            contentDescription = contentDescription,
            tint = colors.textSecondary,
            modifier = Modifier.size(19.dp),
        )
    }
}

@Composable
private fun LocusBottomNav(
    activeTab: LocusTab,
    actionBadgeCount: Int,
    onSelectTab: (LocusTab) -> Unit,
) {
    val colors = LocusTheme.colors
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .background(colors.surfaceNav)
            .windowInsetsPadding(WindowInsets.navigationBars),
    ) {
        HorizontalDivider(thickness = 1.dp, color = colors.borderSubtle)
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .height(64.dp)
                .padding(horizontal = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LocusTab.entries.forEach { tab ->
                val selected = activeTab == tab
                val badgeCount = if (tab == LocusTab.Actions) actionBadgeCount else 0
                val interactionSource = remember { MutableInteractionSource() }
                Column(
                    modifier = Modifier
                        .weight(1f)
                        .fillMaxHeight()
                        .pressScale(interactionSource, pressedScale = 0.96f)
                        .clickable(
                            interactionSource = interactionSource,
                            indication = null,
                            onClick = { onSelectTab(tab) },
                        ),
                    horizontalAlignment = Alignment.CenterHorizontally,
                    verticalArrangement = Arrangement.Center,
                ) {
                    Box(
                        modifier = Modifier
                            .clip(RoundedCornerShape(100.dp))
                            .background(if (selected) colors.accentSubtle else Color.Transparent)
                            .padding(horizontal = 16.dp, vertical = 4.dp),
                        contentAlignment = Alignment.Center,
                    ) {
                        if (badgeCount > 0) {
                            BadgedBox(
                                badge = {
                                    Badge(
                                        containerColor = colors.warning,
                                        contentColor = Color(0xFF1F1402),
                                    ) {
                                        Text(
                                            text = "$badgeCount",
                                            style = MaterialTheme.typography.labelSmall.copy(
                                                fontWeight = FontWeight.Bold,
                                                fontFeatureSettings = "tnum",
                                            ),
                                        )
                                    }
                                },
                            ) {
                                Icon(
                                    imageVector = if (selected) tab.selectedIcon else tab.unselectedIcon,
                                    contentDescription = tab.label,
                                    tint = if (selected) colors.accent else colors.textMuted,
                                    modifier = Modifier.size(21.dp),
                                )
                            }
                        } else {
                            Icon(
                                imageVector = if (selected) tab.selectedIcon else tab.unselectedIcon,
                                contentDescription = tab.label,
                                tint = if (selected) colors.accent else colors.textMuted,
                                modifier = Modifier.size(21.dp),
                            )
                        }
                    }
                    Spacer(Modifier.height(3.dp))
                    Text(
                        text = tab.label,
                        style = MaterialTheme.typography.labelSmall.copy(
                            fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Medium,
                        ),
                        color = if (selected) colors.textPrimary else colors.textMuted,
                        maxLines = 1,
                    )
                }
            }
        }
    }
}

@Composable
private fun ThreadsView(
    state: LocusUiState,
    onSend: (String) -> Unit,
    onOpenPair: () -> Unit,
) {
    val colors = LocusTheme.colors
    var draft by remember { mutableStateOf("") }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .imePadding(),
    ) {
        if (state.messages.isEmpty()) {
            Box(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxWidth(),
                contentAlignment = Alignment.Center,
            ) {
                LocusHeroEmptyState(
                    title = if (state.paired) "Ready for instructions" else "Zero-trust agent control",
                    subtitle = if (state.paired) {
                        "Send a task below. Your daemon executes autonomously on your VM even while offline."
                    } else {
                        "Pair with your self-hosted Locus daemon over Noise_IK end-to-end encryption."
                    },
                    actionLabel = if (!state.paired) "Pair with VM" else null,
                    actionIcon = if (!state.paired) Icons.Outlined.QrCode2 else null,
                    onAction = if (!state.paired) onOpenPair else null,
                )
            }
        } else {
            LazyColumn(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxWidth(),
                contentPadding = PaddingValues(horizontal = 16.dp, vertical = 16.dp),
                verticalArrangement = Arrangement.spacedBy(14.dp),
            ) {
                items(state.messages, key = { it.id }) { msg ->
                    MessageRow(msg = msg)
                }
            }
        }

        // Docked obsidian composer
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .background(colors.canvas),
        ) {
            HorizontalDivider(thickness = 1.dp, color = colors.borderSubtle)
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 14.dp, vertical = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                OutlinedTextField(
                    value = draft,
                    onValueChange = { draft = it },
                    placeholder = {
                        Text(
                            text = if (state.connected) "Ask Locus to run a task…" else "Connect to a VM to send tasks…",
                            style = MaterialTheme.typography.bodyMedium,
                        )
                    },
                    shape = RoundedCornerShape(22.dp),
                    colors = locusTextFieldColors(),
                    textStyle = MaterialTheme.typography.bodyMedium,
                    singleLine = true,
                    modifier = Modifier.weight(1f),
                )

                val canSend = state.connected && draft.isNotBlank()
                val sendInteraction = remember { MutableInteractionSource() }
                Box(
                    modifier = Modifier
                        .size(46.dp)
                        .pressScale(sendInteraction, pressedScale = 0.94f)
                        .clip(CircleShape)
                        .background(if (canSend) colors.accent else colors.surfaceElevated)
                        .border(
                            width = 1.dp,
                            color = if (canSend) colors.accent else colors.borderSubtle,
                            shape = CircleShape,
                        )
                        .clickable(
                            enabled = canSend,
                            interactionSource = sendInteraction,
                            indication = null,
                            onClick = {
                                if (draft.isNotBlank()) {
                                    onSend(draft.trim())
                                    draft = ""
                                }
                            },
                        ),
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        imageVector = Icons.AutoMirrored.Filled.Send,
                        contentDescription = "Send task",
                        tint = if (canSend) colors.onAccent else colors.textMuted,
                        modifier = Modifier.size(19.dp),
                    )
                }
            }
        }
    }
}

@Composable
private fun MessageRow(msg: ChatMessage) {
    val colors = LocusTheme.colors
    val isUser = msg.role == "user"

    if (isUser) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.End,
        ) {
            Surface(
                color = colors.accentSubtle,
                shape = RoundedCornerShape(topStart = 18.dp, topEnd = 18.dp, bottomStart = 18.dp, bottomEnd = 5.dp),
                border = BorderStroke(1.dp, colors.accentBorder),
                modifier = Modifier.widthIn(max = 310.dp),
            ) {
                Text(
                    text = msg.content,
                    style = MaterialTheme.typography.bodyLarge,
                    color = colors.textPrimary,
                    modifier = Modifier.padding(horizontal = 14.dp, vertical = 11.dp),
                )
            }
        }
    } else {
        Column(
            modifier = Modifier.fillMaxWidth(),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                LocusEmblem(size = 22.dp, cornerRadius = 6.dp)
                Text(
                    text = msg.role.replaceFirstChar { it.uppercase() },
                    style = MaterialTheme.typography.labelMedium.copy(fontWeight = FontWeight.SemiBold),
                    color = colors.textSecondary,
                )
            }
            Surface(
                color = colors.surface,
                shape = RoundedCornerShape(topStart = 5.dp, topEnd = 18.dp, bottomStart = 18.dp, bottomEnd = 18.dp),
                border = BorderStroke(1.dp, colors.borderSubtle),
                modifier = Modifier.fillMaxWidth(),
            ) {
                Text(
                    text = msg.content,
                    style = MaterialTheme.typography.bodyLarge,
                    color = colors.textPrimary,
                    modifier = Modifier.padding(horizontal = 15.dp, vertical = 13.dp),
                )
            }
        }
    }
}

@Composable
private fun ActionQueueView(
    state: LocusUiState,
    onDecideApproval: (String, String) -> Unit,
    onToggleStream: () -> Unit,
    onResumeTakeover: (String) -> Unit,
    onBrowserTap: (Double, Double) -> Unit,
    onSubmitSecret: (String, String) -> Unit,
) {
    val colors = LocusTheme.colors

    if (state.approvals.isEmpty() && state.takeover == null) {
        Box(
            modifier = Modifier.fillMaxSize(),
            contentAlignment = Alignment.Center,
        ) {
            LocusQuietEmptyState(
                icon = Icons.Outlined.VerifiedUser,
                title = "All clear",
                subtitle = "Pending tool approvals and live browser handoffs appear here when a task requires your decision.",
            )
        }
        return
    }

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        state.takeover?.let { takeover ->
            item(key = "takeover-${takeover.taskId}") {
                LocusSurfaceCard(borderColor = colors.warningBorder) {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        LocusStatusPill(
                            label = "Browser takeover",
                            icon = Icons.Outlined.Videocam,
                            tint = colors.warning,
                            background = colors.warningSubtle,
                            border = colors.warningBorder,
                        )
                        Text(
                            text = takeover.reason,
                            style = MaterialTheme.typography.labelMedium,
                            color = colors.textSecondary,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                    Spacer(Modifier.height(10.dp))
                    LocusCodeWell(text = takeover.url)
                    Spacer(Modifier.height(12.dp))
                    Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                        LocusPrimaryButton(
                            text = if (state.streamingEnabled) "Stop stream" else "Live stream",
                            icon = if (state.streamingEnabled) Icons.Outlined.StopCircle else Icons.Outlined.Videocam,
                            onClick = onToggleStream,
                            modifier = Modifier.weight(1f),
                        )
                        LocusSecondaryButton(
                            text = "Resume task",
                            icon = Icons.Outlined.PlayArrow,
                            onClick = { onResumeTakeover(takeover.taskId) },
                            modifier = Modifier.weight(1f),
                        )
                    }

                    state.browserFrame?.let { frame ->
                        val bmp = remember(frame.jpegBase64) {
                            runCatching {
                                val bytes = Base64.decode(frame.jpegBase64, Base64.DEFAULT)
                                BitmapFactory.decodeByteArray(bytes, 0, bytes.size)?.asImageBitmap()
                            }.getOrNull()
                        }
                        if (bmp != null) {
                            Spacer(Modifier.height(12.dp))
                            Image(
                                bitmap = bmp,
                                contentDescription = "Camoucat live frame",
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .aspectRatio(16f / 9f)
                                    .clip(RoundedCornerShape(10.dp))
                                    .border(1.dp, colors.imageOutline, RoundedCornerShape(10.dp))
                                    .pointerInput(Unit) {
                                        detectTapGestures { offset ->
                                            val nx = (offset.x / size.width.toFloat()).coerceIn(0f, 1f)
                                            val ny = (offset.y / size.height.toFloat()).coerceIn(0f, 1f)
                                            onBrowserTap(nx.toDouble(), ny.toDouble())
                                        }
                                    },
                            )
                        }
                    }

                    state.secretForm?.let { form ->
                        var secretVal by remember(form.formId) { mutableStateOf("") }
                        Spacer(Modifier.height(14.dp))
                        HorizontalDivider(thickness = 1.dp, color = colors.borderSubtle)
                        Spacer(Modifier.height(14.dp))
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(6.dp),
                        ) {
                            Icon(
                                imageVector = Icons.Outlined.Shield,
                                contentDescription = null,
                                tint = colors.accent,
                                modifier = Modifier.size(16.dp),
                            )
                            Text(
                                text = "Direct secret handoff",
                                style = MaterialTheme.typography.titleSmall,
                                color = colors.textPrimary,
                            )
                        }
                        Spacer(Modifier.height(4.dp))
                        Text(
                            text = "Injected directly to browserd or vault. Never stored in logs or LLM transcripts.",
                            style = MaterialTheme.typography.bodySmall,
                            color = colors.textMuted,
                        )
                        Spacer(Modifier.height(10.dp))
                        OutlinedTextField(
                            value = secretVal,
                            onValueChange = { secretVal = it },
                            label = { Text(form.label) },
                            visualTransformation = PasswordVisualTransformation(),
                            singleLine = true,
                            shape = RoundedCornerShape(12.dp),
                            colors = locusTextFieldColors(),
                            modifier = Modifier.fillMaxWidth(),
                        )
                        Spacer(Modifier.height(10.dp))
                        LocusPrimaryButton(
                            text = "Submit masked secret",
                            icon = Icons.Outlined.Key,
                            enabled = secretVal.isNotEmpty(),
                            onClick = {
                                onSubmitSecret(form.formId, secretVal)
                                secretVal = ""
                            },
                            modifier = Modifier.fillMaxWidth(),
                        )
                    }
                }
            }
        }

        items(state.approvals, key = { it.id }) { ap ->
            ApprovalCard(ap = ap, onDecision = { d -> onDecideApproval(ap.id, d) })
        }
    }
}

@Composable
private fun ApprovalCard(
    ap: ApprovalItem,
    onDecision: (String) -> Unit,
) {
    val colors = LocusTheme.colors
    LocusSurfaceCard(
        borderColor = if (ap.tainted) colors.dangerBorder else colors.borderSubtle,
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween,
        ) {
            Text(
                text = ap.toolName,
                style = MaterialTheme.typography.titleMedium.copy(fontFamily = FontFamily.Monospace),
                color = colors.textPrimary,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            if (ap.tainted) {
                Spacer(Modifier.width(8.dp))
                LocusStatusPill(
                    label = "Tainted",
                    icon = Icons.Outlined.WarningAmber,
                    tint = colors.danger,
                    background = colors.dangerSubtle,
                    border = colors.dangerBorder,
                )
            }
        }

        if (!ap.reviewVerdict.isNullOrBlank() || !ap.reviewNote.isNullOrBlank()) {
            Spacer(Modifier.height(8.dp))
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                ap.reviewVerdict?.let { verdict ->
                    Surface(
                        color = colors.warningSubtle,
                        shape = RoundedCornerShape(6.dp),
                        border = BorderStroke(1.dp, colors.warningBorder),
                    ) {
                        Text(
                            text = verdict,
                            style = MaterialTheme.typography.labelSmall,
                            color = colors.warning,
                            modifier = Modifier.padding(horizontal = 7.dp, vertical = 3.dp),
                        )
                    }
                }
                ap.reviewNote?.let { note ->
                    Text(
                        text = note,
                        style = MaterialTheme.typography.bodySmall,
                        color = colors.textSecondary,
                    )
                }
            }
        }

        ap.diffStat?.let { diff ->
            Spacer(Modifier.height(10.dp))
            LocusCodeWell(text = diff, accentLabel = "Diff")
        }

        Spacer(Modifier.height(10.dp))
        LocusCodeWell(text = ap.argsJson, accentLabel = "Arguments")

        Spacer(Modifier.height(14.dp))
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LocusPrimaryButton(
                text = "Allow once",
                onClick = { onDecision("allow_once") },
                modifier = Modifier.weight(1f),
            )
            LocusSecondaryButton(
                text = "Always",
                onClick = { onDecision("always_allow") },
            )
            TextButton(
                onClick = { onDecision("reject") },
                shape = RoundedCornerShape(12.dp),
                modifier = Modifier.heightIn(min = 44.dp),
            ) {
                Text(
                    text = "Reject",
                    style = MaterialTheme.typography.labelLarge,
                    color = colors.danger,
                )
            }
        }
    }
}

@Composable
private fun ActivityBriefingsView(state: LocusUiState) {
    if (state.activities.isEmpty()) {
        Box(
            modifier = Modifier.fillMaxSize(),
            contentAlignment = Alignment.Center,
        ) {
            LocusQuietEmptyState(
                icon = Icons.Outlined.Notifications,
                title = "No activity yet",
                subtitle = "Durable daemon events, task transitions, and routine alerts stream here in monotonic order.",
            )
        }
        return
    }

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        items(state.activities.asReversed(), key = { "${it.seq}-${it.kind}" }) { act ->
            ActivityRow(act = act)
        }
    }
}

@Composable
private fun ActivityRow(act: ActivityEntry) {
    val colors = LocusTheme.colors
    Surface(
        modifier = Modifier.fillMaxWidth(),
        color = if (act.isAlert) colors.warningSubtle else colors.surface,
        shape = RoundedCornerShape(14.dp),
        border = BorderStroke(1.dp, if (act.isAlert) colors.warningBorder else colors.borderSubtle),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .height(IntrinsicSize.Min),
        ) {
            Box(
                modifier = Modifier
                    .width(3.dp)
                    .fillMaxHeight()
                    .background(if (act.isAlert) colors.warning else colors.borderStrong),
            )
            Column(
                modifier = Modifier
                    .weight(1f)
                    .padding(horizontal = 14.dp, vertical = 12.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.SpaceBetween,
                ) {
                    Text(
                        text = act.kind,
                        style = MaterialTheme.typography.titleSmall,
                        color = if (act.isAlert) colors.warning else colors.textPrimary,
                    )
                    Text(
                        text = "#${act.seq}",
                        style = MaterialTheme.typography.labelSmall.copy(
                            fontFamily = FontFamily.Monospace,
                            fontFeatureSettings = "tnum",
                        ),
                        color = colors.textMuted,
                    )
                }
                Text(
                    text = act.summary,
                    style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                    color = colors.textSecondary,
                )
            }
        }
    }
}

@Composable
private fun MemoryAndVmsView(
    state: LocusUiState,
    onOpenPair: () -> Unit,
    onSaveMemory: (String, String, String) -> Unit,
    onDeleteMemory: (String) -> Unit,
    onRunRoutine: (String) -> Unit,
) {
    val colors = LocusTheme.colors
    var key by remember { mutableStateOf("") }
    var value by remember { mutableStateOf("") }
    var category by remember { mutableStateOf("fact") }
    val categories = listOf(
        "preference" to "Preference",
        "fact" to "Fact",
        "playbook" to "Playbook",
        "correction" to "Correction",
    )

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        // Paired VM card
        item(key = "vm-card") {
            LocusSurfaceCard {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(12.dp),
                ) {
                    LocusEmblem(size = 42.dp, cornerRadius = 12.dp)
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = "Paired daemon",
                            style = MaterialTheme.typography.titleMedium,
                            color = colors.textPrimary,
                        )
                        Spacer(Modifier.height(2.dp))
                        Text(
                            text = state.vmEndpoint.ifBlank { "No VM paired yet" },
                            style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                            color = colors.textSecondary,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
                if (state.deviceId.isNotBlank()) {
                    Spacer(Modifier.height(10.dp))
                    Text(
                        text = "Device ID: ${state.deviceId}",
                        style = MaterialTheme.typography.labelSmall.copy(fontFamily = FontFamily.Monospace),
                        color = colors.textMuted,
                    )
                }
                Spacer(Modifier.height(14.dp))
                LocusSecondaryButton(
                    text = if (state.paired) "Pair new VM" else "Pair with VM",
                    icon = Icons.Outlined.Link,
                    onClick = onOpenPair,
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        }

        // Memory composer card
        item(key = "memory-composer") {
            LocusSurfaceCard {
                Text(
                    text = "Store memory",
                    style = MaterialTheme.typography.titleMedium,
                    color = colors.textPrimary,
                )
                Spacer(Modifier.height(4.dp))
                Text(
                    text = "Persistent context scoped across tasks on your daemon.",
                    style = MaterialTheme.typography.bodySmall,
                    color = colors.textSecondary,
                )
                Spacer(Modifier.height(12.dp))
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    categories.forEach { (id, label) ->
                        val selected = category == id
                        FilterChip(
                            selected = selected,
                            onClick = { category = id },
                            label = {
                                Text(
                                    text = label,
                                    style = MaterialTheme.typography.labelMedium,
                                )
                            },
                            shape = RoundedCornerShape(10.dp),
                            colors = FilterChipDefaults.filterChipColors(
                                containerColor = colors.surfaceCode,
                                labelColor = colors.textSecondary,
                                selectedContainerColor = colors.accentSubtle,
                                selectedLabelColor = colors.accent,
                            ),
                            border = FilterChipDefaults.filterChipBorder(
                                enabled = true,
                                selected = selected,
                                borderColor = colors.borderSubtle,
                                selectedBorderColor = colors.accentBorder,
                            ),
                        )
                    }
                }
                Spacer(Modifier.height(12.dp))
                OutlinedTextField(
                    value = key,
                    onValueChange = { key = it },
                    label = { Text("Key") },
                    singleLine = true,
                    shape = RoundedCornerShape(12.dp),
                    colors = locusTextFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(10.dp))
                OutlinedTextField(
                    value = value,
                    onValueChange = { value = it },
                    label = { Text("Value") },
                    minLines = 2,
                    shape = RoundedCornerShape(12.dp),
                    colors = locusTextFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(14.dp))
                LocusPrimaryButton(
                    text = "Save memory",
                    enabled = state.connected && key.isNotBlank() && value.isNotBlank(),
                    onClick = {
                        onSaveMemory(category, key.trim(), value.trim())
                        key = ""
                        value = ""
                    },
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        }

        if (state.memories.isNotEmpty()) {
            item(key = "memories-header") {
                Text(
                    text = "Saved memories",
                    style = MaterialTheme.typography.titleSmall,
                    color = colors.textSecondary,
                    modifier = Modifier.padding(top = 4.dp, start = 2.dp),
                )
            }
            items(state.memories, key = { it.id }) { m ->
                MemoryRow(memory = m, onDelete = { onDeleteMemory(m.id) })
            }
        }

        if (state.routines.isNotEmpty()) {
            item(key = "routines-header") {
                Text(
                    text = "Autonomous routines",
                    style = MaterialTheme.typography.titleSmall,
                    color = colors.textSecondary,
                    modifier = Modifier.padding(top = 4.dp, start = 2.dp),
                )
            }
            items(state.routines, key = { it.id }) { rt ->
                RoutineRow(routine = rt, onRun = { onRunRoutine(rt.id) })
            }
        }
    }
}

@Composable
private fun MemoryRow(
    memory: MemoryEntry,
    onDelete: () -> Unit,
) {
    val colors = LocusTheme.colors
    Surface(
        modifier = Modifier.fillMaxWidth(),
        color = colors.surface,
        shape = RoundedCornerShape(14.dp),
        border = BorderStroke(1.dp, colors.borderSubtle),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(start = 14.dp, top = 12.dp, bottom = 12.dp, end = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Surface(
                        color = colors.surfaceElevated,
                        shape = RoundedCornerShape(6.dp),
                        border = BorderStroke(1.dp, colors.borderSubtle),
                    ) {
                        Text(
                            text = memory.category.replaceFirstChar { it.uppercase() },
                            style = MaterialTheme.typography.labelSmall,
                            color = colors.accent,
                            modifier = Modifier.padding(horizontal = 7.dp, vertical = 2.dp),
                        )
                    }
                    Text(
                        text = memory.key,
                        style = MaterialTheme.typography.titleSmall,
                        color = colors.textPrimary,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
                Text(
                    text = memory.value,
                    style = MaterialTheme.typography.bodySmall,
                    color = colors.textSecondary,
                )
            }
            IconButton(onClick = onDelete) {
                Icon(
                    imageVector = Icons.Outlined.DeleteOutline,
                    contentDescription = "Delete memory",
                    tint = colors.danger,
                    modifier = Modifier.size(20.dp),
                )
            }
        }
    }
}

@Composable
private fun RoutineRow(
    routine: RoutineEntry,
    onRun: () -> Unit,
) {
    val colors = LocusTheme.colors
    Surface(
        modifier = Modifier.fillMaxWidth(),
        color = colors.surface,
        shape = RoundedCornerShape(14.dp),
        border = BorderStroke(1.dp, colors.borderSubtle),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 14.dp, vertical = 12.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Box(
                modifier = Modifier
                    .size(38.dp)
                    .clip(RoundedCornerShape(10.dp))
                    .background(colors.surfaceElevated)
                    .border(1.dp, colors.borderSubtle, RoundedCornerShape(10.dp)),
                contentAlignment = Alignment.Center,
            ) {
                Icon(
                    imageVector = Icons.Outlined.Schedule,
                    contentDescription = null,
                    tint = if (routine.enabled) colors.accent else colors.textMuted,
                    modifier = Modifier.size(19.dp),
                )
            }
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(2.dp),
            ) {
                Text(
                    text = routine.scheduleExpr,
                    style = MaterialTheme.typography.titleSmall.copy(fontFamily = FontFamily.Monospace),
                    color = colors.textPrimary,
                )
                Text(
                    text = "${routine.triggerType}  |  zero inputs: ${routine.consecutiveZeroInputs}",
                    style = MaterialTheme.typography.labelSmall.copy(fontFeatureSettings = "tnum"),
                    color = colors.textMuted,
                )
            }
            LocusSecondaryButton(
                text = "Run",
                icon = Icons.Outlined.PlayArrow,
                onClick = onRun,
            )
        }
    }
}

@Composable
private fun PairingDialog(
    onDismiss: () -> Unit,
    onPair: (String) -> Unit,
) {
    val colors = LocusTheme.colors
    var qrJson by remember { mutableStateOf("") }
    var parseError by remember { mutableStateOf<String?>(null) }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false),
    ) {
        Surface(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 20.dp),
            color = colors.surfaceElevated,
            shape = RoundedCornerShape(24.dp),
            border = BorderStroke(1.dp, colors.borderStrong),
        ) {
            Column(
                modifier = Modifier.padding(22.dp),
                verticalArrangement = Arrangement.spacedBy(14.dp),
            ) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(12.dp),
                ) {
                    LocusEmblem(size = 40.dp, cornerRadius = 11.dp)
                    Column {
                        Text(
                            text = "Pair with Locus VM",
                            style = MaterialTheme.typography.titleLarge,
                            color = colors.textPrimary,
                        )
                        Text(
                            text = "Noise_IK end-to-end encrypted session",
                            style = MaterialTheme.typography.bodySmall,
                            color = colors.textSecondary,
                        )
                    }
                }

                Text(
                    text = "Run locus pair on your host over SSH, then paste the 120-second single-use QR JSON payload below.",
                    style = MaterialTheme.typography.bodySmall,
                    color = colors.textSecondary,
                )

                OutlinedTextField(
                    value = qrJson,
                    onValueChange = {
                        qrJson = it
                        parseError = null
                    },
                    label = { Text("QR JSON payload") },
                    placeholder = {
                        Text(
                            text = "{\"v\":\"locus.v1\",\"transport\":\"wss://...\"}",
                            style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                        )
                    },
                    textStyle = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                    minLines = 4,
                    maxLines = 6,
                    shape = RoundedCornerShape(12.dp),
                    colors = locusTextFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )

                parseError?.let { err ->
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clip(RoundedCornerShape(10.dp))
                            .background(colors.dangerSubtle)
                            .border(1.dp, colors.dangerBorder, RoundedCornerShape(10.dp))
                            .padding(horizontal = 12.dp, vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        Icon(
                            imageVector = Icons.Outlined.ErrorOutline,
                            contentDescription = null,
                            tint = colors.danger,
                            modifier = Modifier.size(16.dp),
                        )
                        Text(
                            text = err,
                            color = colors.danger,
                            style = MaterialTheme.typography.labelMedium,
                        )
                    }
                }

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    LocusSecondaryButton(
                        text = "Cancel",
                        onClick = onDismiss,
                        modifier = Modifier.weight(1f),
                    )
                    LocusPrimaryButton(
                        text = "Pair E2EE",
                        icon = Icons.Outlined.Lock,
                        enabled = qrJson.isNotBlank(),
                        onClick = {
                            try {
                                onPair(qrJson)
                            } catch (e: Exception) {
                                parseError = e.message ?: "Invalid QR JSON"
                            }
                        },
                        modifier = Modifier.weight(1f),
                    )
                }
            }
        }
    }
}

@Preview(showBackground = true, name = "Locus Threads Empty")
@Composable
private fun LocusThreadsEmptyPreview() {
    LocusTheme {
        LocusAppShell(
            state = LocusUiState(),
            activeTab = LocusTab.Threads,
            onSelectTab = {},
            onOpenPair = {},
            onSyncOrReconnect = {},
            onSendChat = {},
            onDecideApproval = { _, _ -> },
            onToggleStream = {},
            onResumeTakeover = {},
            onBrowserTap = { _, _ -> },
            onSubmitSecret = { _, _ -> },
            onSaveMemory = { _, _, _ -> },
            onDeleteMemory = {},
            onRunRoutine = {},
        )
    }
}

@Preview(showBackground = true, name = "Locus Actions Tainted Approval")
@Composable
private fun LocusActionsPreview() {
    LocusTheme {
        LocusAppShell(
            state = LocusUiState(
                connected = true,
                paired = true,
                lastSeenSeq = 104,
                approvals = listOf(
                    ApprovalItem(
                        id = "ap-1",
                        taskId = "task-1",
                        stepIndex = 3,
                        toolName = "github.create_pr",
                        argsJson = """{"repo":"mevarx/Locus","branch":"fix/ui-polish","title":"Polish Android UI"}""",
                        tainted = true,
                        reviewVerdict = "review",
                        reviewNote = "Task ingested untrusted page content before requesting PR creation.",
                    )
                ),
            ),
            activeTab = LocusTab.Actions,
            onSelectTab = {},
            onOpenPair = {},
            onSyncOrReconnect = {},
            onSendChat = {},
            onDecideApproval = { _, _ -> },
            onToggleStream = {},
            onResumeTakeover = {},
            onBrowserTap = { _, _ -> },
            onSubmitSecret = { _, _ -> },
            onSaveMemory = { _, _, _ -> },
            onDeleteMemory = {},
            onRunRoutine = {},
        )
    }
}

@Preview(showBackground = true, name = "Pairing Dialog")
@Composable
private fun PairingDialogPreview() {
    LocusTheme {
        Box(
            modifier = Modifier
                .fillMaxSize()
                .background(LocusTheme.colors.canvas),
        ) {
            PairingDialog(onDismiss = {}, onPair = {})
        }
    }
}
