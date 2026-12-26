package dev.locus.ui

import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color

private val LocusDarkScheme = darkColorScheme(
    primary = Color(0xFF4F9CF9),
    onPrimary = Color(0xFF061626),
    secondary = Color(0xFF34D399),
    tertiary = Color(0xFFF59E0B),
    error = Color(0xFFF87171),
    background = Color(0xFF0B1017),
    surface = Color(0xFF131B26),
    onBackground = Color(0xFFE6EDF3),
    onSurface = Color(0xFFE6EDF3),
)

@Composable
fun LocusTheme(content: @Composable () -> Unit) {
    MaterialTheme(
        colorScheme = LocusDarkScheme,
        content = content,
    )
}
