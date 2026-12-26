package dev.locus.ui

import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.interaction.collectIsPressedAsState
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.composed
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.locus.R

/**
 * Tactile press feedback (`scale(0.97)` on press, 140ms ease-out).
 */
fun Modifier.pressScale(
    interactionSource: MutableInteractionSource,
    pressedScale: Float = 0.97f,
): Modifier = composed {
    val pressed by interactionSource.collectIsPressedAsState()
    val scale by animateFloatAsState(
        targetValue = if (pressed) pressedScale else 1f,
        animationSpec = tween(durationMillis = 140, easing = FastOutSlowInEasing),
        label = "pressScale",
    )
    graphicsLayer {
        scaleX = scale
        scaleY = scale
    }
}

/**
 * Structural dark surface container with 18dp radius and 1dp subtle hairline border.
 */
@Composable
fun LocusSurfaceCard(
    modifier: Modifier = Modifier,
    borderColor: Color = LocusTheme.colors.borderSubtle,
    containerColor: Color = LocusTheme.colors.surface,
    contentPadding: PaddingValues = PaddingValues(16.dp),
    content: @Composable ColumnScope.() -> Unit,
) {
    Surface(
        modifier = modifier.fillMaxWidth(),
        color = containerColor,
        shape = RoundedCornerShape(18.dp),
        border = BorderStroke(1.dp, borderColor),
    ) {
        Column(
            modifier = Modifier.padding(contentPadding),
            content = content,
        )
    }
}

/**
 * Primary filled CTA — only one per card/view so emphasis stays unambiguous.
 */
@Composable
fun LocusPrimaryButton(
    text: String,
    onClick: () -> Unit,
    modifier: Modifier = Modifier,
    enabled: Boolean = true,
    icon: ImageVector? = null,
) {
    val interactionSource = remember { MutableInteractionSource() }
    val colors = LocusTheme.colors
    Button(
        onClick = onClick,
        enabled = enabled,
        interactionSource = interactionSource,
        shape = RoundedCornerShape(12.dp),
        colors = ButtonDefaults.buttonColors(
            containerColor = colors.accent,
            contentColor = colors.onAccent,
            disabledContainerColor = colors.surfaceElevated,
            disabledContentColor = colors.textMuted,
        ),
        contentPadding = PaddingValues(
            start = if (icon != null) 14.dp else 18.dp,
            end = 18.dp,
            top = 11.dp,
            bottom = 11.dp,
        ),
        modifier = modifier
            .heightIn(min = 44.dp)
            .pressScale(interactionSource),
    ) {
        if (icon != null) {
            Icon(
                imageVector = icon,
                contentDescription = null,
                modifier = Modifier.size(17.dp),
            )
            Spacer(Modifier.width(8.dp))
        }
        Text(
            text = text,
            style = MaterialTheme.typography.labelLarge.copy(fontWeight = FontWeight.SemiBold),
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * Neutral secondary outlined button for peer actions beside a primary CTA.
 */
@Composable
fun LocusSecondaryButton(
    text: String,
    onClick: () -> Unit,
    modifier: Modifier = Modifier,
    enabled: Boolean = true,
    icon: ImageVector? = null,
) {
    val interactionSource = remember { MutableInteractionSource() }
    val colors = LocusTheme.colors
    OutlinedButton(
        onClick = onClick,
        enabled = enabled,
        interactionSource = interactionSource,
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(1.dp, if (enabled) colors.borderStrong else colors.borderSubtle),
        colors = ButtonDefaults.outlinedButtonColors(
            containerColor = colors.surfaceElevated,
            contentColor = colors.textPrimary,
            disabledContentColor = colors.textMuted,
        ),
        contentPadding = PaddingValues(
            start = if (icon != null) 12.dp else 16.dp,
            end = 16.dp,
            top = 11.dp,
            bottom = 11.dp,
        ),
        modifier = modifier
            .heightIn(min = 44.dp)
            .pressScale(interactionSource),
    ) {
        if (icon != null) {
            Icon(
                imageVector = icon,
                contentDescription = null,
                modifier = Modifier.size(17.dp),
            )
            Spacer(Modifier.width(7.dp))
        }
        Text(
            text = text,
            style = MaterialTheme.typography.labelLarge,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * Semantic status pill with icon + text (never color alone, never bare dots).
 */
@Composable
fun LocusStatusPill(
    label: String,
    icon: ImageVector,
    tint: Color,
    background: Color,
    border: Color,
    modifier: Modifier = Modifier,
    tabularSuffix: String? = null,
) {
    Surface(
        modifier = modifier,
        color = background,
        shape = RoundedCornerShape(100.dp),
        border = BorderStroke(1.dp, border),
    ) {
        Row(
            modifier = Modifier.padding(horizontal = 10.dp, vertical = 5.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(5.dp),
        ) {
            Icon(
                imageVector = icon,
                contentDescription = null,
                tint = tint,
                modifier = Modifier.size(13.dp),
            )
            Text(
                text = label,
                style = MaterialTheme.typography.labelMedium,
                color = tint,
                maxLines = 1,
            )
            if (!tabularSuffix.isNullOrBlank()) {
                Text(
                    text = tabularSuffix,
                    style = MaterialTheme.typography.labelMedium.copy(
                        fontFamily = FontFamily.Monospace,
                        fontFeatureSettings = "tnum",
                    ),
                    color = tint.copy(alpha = 0.82f),
                    maxLines = 1,
                )
            }
        }
    }
}

/**
 * Recessed monospace code container (concentric 10dp radius inside 18dp card).
 */
@Composable
fun LocusCodeWell(
    text: String,
    modifier: Modifier = Modifier,
    accentLabel: String? = null,
) {
    val colors = LocusTheme.colors
    Column(
        modifier = modifier
            .fillMaxWidth()
            .clip(RoundedCornerShape(10.dp))
            .background(colors.surfaceCode)
            .border(1.dp, colors.borderSubtle, RoundedCornerShape(10.dp))
            .padding(horizontal = 12.dp, vertical = 10.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        if (!accentLabel.isNullOrBlank()) {
            Text(
                text = accentLabel,
                style = MaterialTheme.typography.labelSmall.copy(
                    fontFamily = FontFamily.Monospace,
                ),
                color = colors.textMuted,
            )
        }
        SelectionContainer {
            Text(
                text = text,
                style = MaterialTheme.typography.bodySmall.copy(
                    fontFamily = FontFamily.Monospace,
                    lineHeight = 19.sp,
                ),
                color = colors.textSecondary,
            )
        }
    }
}

/**
 * Nano Banana titanium-teal emblem sized cleanly for top bar, dialogs, and cards.
 */
@Composable
fun LocusEmblem(
    size: Dp,
    modifier: Modifier = Modifier,
    cornerRadius: Dp = (size * 0.28f),
    showOutline: Boolean = true,
) {
    val shape = RoundedCornerShape(cornerRadius)
    Image(
        painter = painterResource(id = R.drawable.ic_locus_emblem),
        contentDescription = "Locus emblem",
        contentScale = ContentScale.Crop,
        modifier = modifier
            .size(size)
            .clip(shape)
            .then(
                if (showOutline) {
                    Modifier.border(1.dp, LocusTheme.colors.imageOutline, shape)
                } else {
                    Modifier
                }
            ),
    )
}

/**
 * Serene editorial empty state featuring the Nano Banana emblem blended seamlessly into #090D10.
 */
@Composable
fun LocusHeroEmptyState(
    title: String,
    subtitle: String,
    modifier: Modifier = Modifier,
    actionLabel: String? = null,
    actionIcon: ImageVector? = null,
    onAction: (() -> Unit)? = null,
) {
    val colors = LocusTheme.colors
    Column(
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 24.dp, vertical = 28.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Box(
            modifier = Modifier.size(184.dp),
            contentAlignment = Alignment.Center,
        ) {
            Canvas(modifier = Modifier.fillMaxSize()) {
                val center = Offset(size.width / 2f, size.height / 2f)
                drawCircle(
                    brush = Brush.radialGradient(
                        colors = listOf(
                            colors.accent.copy(alpha = 0.14f),
                            colors.accent.copy(alpha = 0.03f),
                            Color.Transparent,
                        ),
                        center = center,
                        radius = size.minDimension * 0.5f,
                    ),
                    radius = size.minDimension * 0.5f,
                    center = center,
                )
            }
            Image(
                painter = painterResource(id = R.drawable.ic_locus_emblem),
                contentDescription = "Locus zero-trust emblem",
                contentScale = ContentScale.Crop,
                modifier = Modifier
                    .size(136.dp)
                    .clip(RoundedCornerShape(28.dp))
                    .border(1.dp, colors.borderSubtle, RoundedCornerShape(28.dp)),
            )
        }
        Spacer(Modifier.height(16.dp))
        Text(
            text = title,
            style = MaterialTheme.typography.headlineSmall,
            color = colors.textPrimary,
            textAlign = TextAlign.Center,
        )
        Spacer(Modifier.height(8.dp))
        Text(
            text = subtitle,
            style = MaterialTheme.typography.bodyMedium,
            color = colors.textSecondary,
            textAlign = TextAlign.Center,
            modifier = Modifier.widthIn(max = 310.dp),
        )
        if (actionLabel != null && onAction != null) {
            Spacer(Modifier.height(22.dp))
            LocusPrimaryButton(
                text = actionLabel,
                icon = actionIcon,
                onClick = onAction,
            )
        }
    }
}

/**
 * Compact empty state for secondary tabs (Actions, Activity).
 */
@Composable
fun LocusQuietEmptyState(
    icon: ImageVector,
    title: String,
    subtitle: String,
    modifier: Modifier = Modifier,
) {
    val colors = LocusTheme.colors
    Column(
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 28.dp, vertical = 48.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Box(
            modifier = Modifier
                .size(56.dp)
                .clip(RoundedCornerShape(16.dp))
                .background(colors.surface)
                .border(1.dp, colors.borderSubtle, RoundedCornerShape(16.dp)),
            contentAlignment = Alignment.Center,
        ) {
            Icon(
                imageVector = icon,
                contentDescription = null,
                tint = colors.textSecondary,
                modifier = Modifier.size(26.dp),
            )
        }
        Spacer(Modifier.height(16.dp))
        Text(
            text = title,
            style = MaterialTheme.typography.titleMedium,
            color = colors.textPrimary,
            textAlign = TextAlign.Center,
        )
        Spacer(Modifier.height(6.dp))
        Text(
            text = subtitle,
            style = MaterialTheme.typography.bodySmall,
            color = colors.textSecondary,
            textAlign = TextAlign.Center,
            modifier = Modifier.widthIn(max = 280.dp),
        )
    }
}

/**
 * Shared styled OutlinedTextField matching the obsidian surface ramp.
 */
@Composable
fun locusTextFieldColors() = OutlinedTextFieldDefaults.colors(
    focusedContainerColor = LocusTheme.colors.surfaceCode,
    unfocusedContainerColor = LocusTheme.colors.surfaceCode,
    disabledContainerColor = LocusTheme.colors.surface,
    focusedBorderColor = LocusTheme.colors.accent,
    unfocusedBorderColor = LocusTheme.colors.borderSubtle,
    cursorColor = LocusTheme.colors.accent,
    focusedTextColor = LocusTheme.colors.textPrimary,
    unfocusedTextColor = LocusTheme.colors.textPrimary,
    focusedLabelColor = LocusTheme.colors.accent,
    unfocusedLabelColor = LocusTheme.colors.textSecondary,
    focusedPlaceholderColor = LocusTheme.colors.textMuted,
    unfocusedPlaceholderColor = LocusTheme.colors.textMuted,
)
