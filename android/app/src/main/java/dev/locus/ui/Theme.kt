package dev.locus.ui

import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Shapes
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.Immutable
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.em
import androidx.compose.ui.unit.sp

/**
 * Semantic color tokens harmonized to the obsidian titanium emblem (#090D10 canvas).
 * Components consume only these semantic roles — never raw hex literals.
 */
@Immutable
data class LocusColors(
    val canvas: Color,
    val surface: Color,
    val surfaceElevated: Color,
    val surfaceNav: Color,
    val surfaceCode: Color,
    val borderSubtle: Color,
    val borderStrong: Color,
    val imageOutline: Color,
    val textPrimary: Color,
    val textSecondary: Color,
    val textMuted: Color,
    val accent: Color,
    val onAccent: Color,
    val accentSubtle: Color,
    val accentBorder: Color,
    val warning: Color,
    val warningSubtle: Color,
    val warningBorder: Color,
    val danger: Color,
    val dangerSubtle: Color,
    val dangerBorder: Color,
)

private val DefaultLocusColors = LocusColors(
    canvas = Color(0xFF090D10),
    surface = Color(0xFF10151C),
    surfaceElevated = Color(0xFF161D26),
    surfaceNav = Color(0xFF0E1318),
    surfaceCode = Color(0xFF0B0F14),
    borderSubtle = Color(0xFF1E2631),
    borderStrong = Color(0xFF2E3A4A),
    imageOutline = Color(0x1AFFFFFF),
    textPrimary = Color(0xFFEEF2F6),
    textSecondary = Color(0xFF98A5B5),
    textMuted = Color(0xFF657282),
    accent = Color(0xFF2DD4BF),
    onAccent = Color(0xFF041C19),
    accentSubtle = Color(0xFF0E2929),
    accentBorder = Color(0xFF1B4D4A),
    warning = Color(0xFFF59E0B),
    warningSubtle = Color(0xFF231A0A),
    warningBorder = Color(0xFF4C3612),
    danger = Color(0xFFF87171),
    dangerSubtle = Color(0xFF271316),
    dangerBorder = Color(0xFF55242A),
)

private val LocalLocusColors = staticCompositionLocalOf { DefaultLocusColors }

private val LocusDarkScheme = darkColorScheme(
    primary = DefaultLocusColors.accent,
    onPrimary = DefaultLocusColors.onAccent,
    primaryContainer = DefaultLocusColors.accentSubtle,
    onPrimaryContainer = DefaultLocusColors.accent,
    secondary = DefaultLocusColors.accent,
    onSecondary = DefaultLocusColors.onAccent,
    tertiary = DefaultLocusColors.warning,
    onTertiary = Color(0xFF1E1403),
    tertiaryContainer = DefaultLocusColors.warningSubtle,
    onTertiaryContainer = DefaultLocusColors.warning,
    error = DefaultLocusColors.danger,
    onError = Color(0xFF2B080A),
    errorContainer = DefaultLocusColors.dangerSubtle,
    onErrorContainer = DefaultLocusColors.danger,
    background = DefaultLocusColors.canvas,
    onBackground = DefaultLocusColors.textPrimary,
    surface = DefaultLocusColors.surface,
    onSurface = DefaultLocusColors.textPrimary,
    surfaceVariant = DefaultLocusColors.surfaceElevated,
    onSurfaceVariant = DefaultLocusColors.textSecondary,
    outline = DefaultLocusColors.borderStrong,
    outlineVariant = DefaultLocusColors.borderSubtle,
)

private val LocusTypography = Typography(
    headlineSmall = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.SemiBold,
        fontSize = 22.sp,
        lineHeight = 28.sp,
        letterSpacing = (-0.02).em,
    ),
    titleLarge = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.SemiBold,
        fontSize = 19.sp,
        lineHeight = 24.sp,
        letterSpacing = (-0.015).em,
    ),
    titleMedium = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.SemiBold,
        fontSize = 16.sp,
        lineHeight = 22.sp,
        letterSpacing = (-0.01).em,
    ),
    titleSmall = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Medium,
        fontSize = 14.sp,
        lineHeight = 20.sp,
    ),
    bodyLarge = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Normal,
        fontSize = 15.sp,
        lineHeight = 23.sp,
    ),
    bodyMedium = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Normal,
        fontSize = 14.sp,
        lineHeight = 21.sp,
    ),
    bodySmall = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Normal,
        fontSize = 13.sp,
        lineHeight = 19.sp,
    ),
    labelLarge = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Medium,
        fontSize = 14.sp,
        lineHeight = 18.sp,
    ),
    labelMedium = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Medium,
        fontSize = 12.sp,
        lineHeight = 16.sp,
    ),
    labelSmall = TextStyle(
        fontFamily = FontFamily.SansSerif,
        fontWeight = FontWeight.Medium,
        fontSize = 11.sp,
        lineHeight = 15.sp,
    ),
)

private val LocusShapes = Shapes(
    small = RoundedCornerShape(10.dp),
    medium = RoundedCornerShape(14.dp),
    large = RoundedCornerShape(18.dp),
    extraLarge = RoundedCornerShape(24.dp),
)

object LocusTheme {
    val colors: LocusColors
        @Composable
        @ReadOnlyComposable
        get() = LocalLocusColors.current
}

@Composable
fun LocusTheme(content: @Composable () -> Unit) {
    CompositionLocalProvider(LocalLocusColors provides DefaultLocusColors) {
        MaterialTheme(
            colorScheme = LocusDarkScheme,
            typography = LocusTypography,
            shapes = LocusShapes,
            content = content,
        )
    }
}
