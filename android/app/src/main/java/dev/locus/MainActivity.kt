package dev.locus

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import dev.locus.crypto.KeyStoreManager
import dev.locus.data.LocusClient
import dev.locus.ui.LocusApp
import dev.locus.ui.LocusTheme

class MainActivity : ComponentActivity() {
    private lateinit var client: LocusClient

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge(
            statusBarStyle = SystemBarStyle.dark(0xFF090D10.toInt()),
            navigationBarStyle = SystemBarStyle.dark(0xFF0E1318.toInt()),
        )
        val keyStore = KeyStoreManager(applicationContext)
        client = LocusClient(keyStore)
        if (client.state.value.paired) {
            client.reconnect()
        }
        setContent {
            LocusTheme {
                LocusApp(client = client)
            }
        }
    }

    override fun onDestroy() {
        super.onDestroy()
        client.disconnect()
    }
}
