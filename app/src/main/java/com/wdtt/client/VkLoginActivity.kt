package com.wdtt.client

import android.annotation.SuppressLint
import android.app.Activity
import android.os.Bundle
import android.webkit.CookieManager
import android.webkit.WebStorage
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.systemBarsPadding
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch

/**
 * Вход в VK для Обхода (с 02.12.2026 VK не пускает в звонки анонимно).
 *
 * Пользователь входит в аккаунт на обычной странице vk.ru (работает и 2FA).
 * Как только у WebView появились куки remixsid (.vk.ru / .vk.com) и
 * p (login.vk.ru / login.vk.com), они сохраняются зашифрованными
 * (VkLoginStore), сессия из WebView стирается, окно закрывается с RESULT_OK.
 * Как VKAuthWebView в anton48/vk-turn-proxy-ios.
 */
class VkLoginActivity : ComponentActivity() {

    private var webView: WebView? = null
    private var pollJob: Job? = null
    private var done = false
    private var statusText by mutableStateOf(
        "Войдите в аккаунт VK. Лучше запасной: VK видит его участником звонка."
    )

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()

        // Чистый лист: в WebView интерфейса не должно остаться прошлой сессии.
        val cm = CookieManager.getInstance()
        cm.setAcceptCookie(true)
        cm.removeAllCookies(null)
        cm.flush()

        setContent {
            WDTTTheme {
                Surface(modifier = Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
                    LoginScreen()
                }
            }
        }
        startPolling()
    }

    @Composable
    private fun LoginScreen() {
        Column(modifier = Modifier.fillMaxSize().systemBarsPadding()) {
            Row(
                modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically
            ) {
                Text(
                    "Вход в VK",
                    style = MaterialTheme.typography.titleMedium,
                    fontWeight = FontWeight.Bold,
                    modifier = Modifier.weight(1f)
                )
                TextButton(onClick = { finishWith(false) }) { Text("Отмена") }
            }
            AndroidView(
                modifier = Modifier.weight(1f).fillMaxWidth(),
                factory = { ctx ->
                    WebView(ctx).apply {
                        settings.javaScriptEnabled = true
                        settings.domStorageEnabled = true
                        CookieManager.getInstance().setAcceptThirdPartyCookies(this, true)
                        webViewClient = object : WebViewClient() {
                            override fun onPageFinished(view: WebView?, url: String?) {
                                tryHarvest()
                            }
                        }
                        loadUrl("https://vk.ru/")
                        webView = this
                    }
                }
            )
            Text(
                statusText,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
                modifier = Modifier.fillMaxWidth().padding(8.dp)
            )
        }
    }

    /** Куки появляются после полного входа (и 2FA) — проверяем раз в 1,2 с. */
    private fun startPolling() {
        pollJob = lifecycleScope.launch {
            while (isActive && !done) {
                delay(1200)
                tryHarvest()
            }
        }
    }

    private fun cookieValue(url: String, name: String): String? {
        val all = CookieManager.getInstance().getCookie(url) ?: return null
        return all.split(';')
            .map { it.trim() }
            .firstOrNull { it.startsWith("$name=") }
            ?.substringAfter('=')
            ?.takeIf { it.isNotBlank() }
    }

    private fun tryHarvest() {
        if (done) return
        val remixsid = cookieValue("https://vk.ru/", "remixsid")
            ?: cookieValue("https://vk.com/", "remixsid")
        val p = cookieValue("https://login.vk.ru/", "p")
            ?: cookieValue("https://login.vk.com/", "p")
        if (remixsid == null || p == null) {
            statusText = "Ожидаю завершения входа…"
            return
        }
        done = true
        pollJob?.cancel()
        statusText = "Вход выполнен ✓"
        val saved = VkLoginStore.save(applicationContext, "remixsid=$remixsid; p=$p")
        if (saved) AppLogger.bypass("[VK] Вход в аккаунт VK сохранён")
        else AppLogger.bypassErr("[VK] Не удалось сохранить вход в VK")
        finishWith(saved)
    }

    private fun finishWith(success: Boolean) {
        pollJob?.cancel()
        clearSession()
        setResult(if (success) Activity.RESULT_OK else Activity.RESULT_CANCELED)
        finish()
    }

    /** Сессию VK в WebView не держим: куки уже сохранены зашифрованными. */
    private fun clearSession() {
        runCatching {
            webView?.stopLoading()
            webView?.clearCache(true)
            WebStorage.getInstance().deleteAllData()
            CookieManager.getInstance().removeAllCookies(null)
            CookieManager.getInstance().flush()
        }
    }

    override fun onDestroy() {
        pollJob?.cancel()
        webView?.destroy()
        webView = null
        super.onDestroy()
    }
}
