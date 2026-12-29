package io.amby.android.i18n

import androidx.compose.runtime.compositionLocalOf
import io.amby.core.i18n.AppLocale

val LocalAppLocale = compositionLocalOf { AppLocale.current }
