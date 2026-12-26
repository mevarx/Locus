package dev.locus.data

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * Receives zero-payload UnifiedPush / ntfy wakeup broadcasts and triggers an immediate
 * encrypted `sync.request` catch-up from the paired VM.
 */
class UnifiedPushReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val client = LocusClient.instance ?: return
        if (client.state.value.connected) {
            client.requestSync()
        } else if (client.state.value.paired) {
            client.reconnect()
        }
    }
}
