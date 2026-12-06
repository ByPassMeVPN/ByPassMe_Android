package com.wdtt.client

import android.annotation.SuppressLint
import android.app.Activity
import android.os.Bundle
import android.os.Message
import android.webkit.CookieManager
import android.webkit.JsResult
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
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
    /** 0 — мобильная страница входа, 1 — десктопная (если VK ID в WebView сбоит). */
    private var attempt = 0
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
                TextButton(onClick = { reloadLogin(next = true) }) { Text("Обновить") }
                TextButton(onClick = { finishWith(false) }) { Text("Отмена") }
            }
            AndroidView(
                modifier = Modifier.weight(1f).fillMaxWidth(),
                factory = { ctx ->
                    WebView(ctx).apply {
                        // Как в proxy-turn-vk-android: VK ID после ввода номера
                        // открывает новое окно (проверка, капча) — без поддержки
                        // окон и JS-окон страница оставалась пустой (серой).
                        settings.javaScriptEnabled = true
                        settings.domStorageEnabled = true
                        @Suppress("DEPRECATION")
                        settings.databaseEnabled = true
                        settings.loadWithOverviewMode = true
                        settings.useWideViewPort = true
                        settings.javaScriptCanOpenWindowsAutomatically = true
                        settings.setSupportMultipleWindows(true)
                        settings.mixedContentMode = WebSettings.MIXED_CONTENT_COMPATIBILITY_MODE
                        settings.userAgentString = userAgentFor(ctx, attempt)
                        CookieManager.getInstance().setAcceptThirdPartyCookies(this, true)
                        webViewClient = object : WebViewClient() {
                            override fun onPageFinished(view: WebView?, url: String?) {
                                tryHarvest()
                            }

                            // Переходы в приложение VK (intent://, vk://) WebView
                            // открыть не может — остаёмся на веб-странице.
                            override fun shouldOverrideUrlLoading(view: WebView?, request: WebResourceRequest?): Boolean {
                                val url = request?.url?.toString().orEmpty()
                                return !(url.startsWith("https://") || url.startsWith("http://") ||
                                    url.startsWith("about:") || url.startsWith("data:") || url.startsWith("blob:"))
                            }
                        }
                        webChromeClient = object : WebChromeClient() {
                            // Новое окно VK ID — в этом же WebView.
                            override fun onCreateWindow(
                                view: WebView,
                                isDialog: Boolean,
                                isUserGesture: Boolean,
                                resultMsg: Message
                            ): Boolean {
                                val transport = resultMsg.obj as? WebView.WebViewTransport ?: return false
                                transport.webView = view
                                resultMsg.sendToTarget()
                                return true
                            }

                            // «Unknown method passed» — VK ID не работает в этом
                            // виде страницы: пробуем десктопную.
                            override fun onJsAlert(view: WebView?, url: String?, message: String?, result: JsResult?): Boolean {
                                if (message.orEmpty().contains("Unknown method", ignoreCase = true) && attempt == 0) {
                                    result?.cancel()
                                    reloadLogin(next = true)
                                    return true
                                }
                                return false
                            }
                        }
                        loadUrl(startUrl(attempt), loadHeaders)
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

    private val loadHeaders = mapOf("Accept-Language" to "ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7")

    private fun startUrl(attempt: Int) =
        if (attempt == 0) "https://m.vk.ru/login" else "https://vk.ru/login"

    private fun userAgentFor(ctx: android.content.Context, attempt: Int): String =
        if (attempt == 0) WebSettings.getDefaultUserAgent(ctx)
        else "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
            "(KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

    /** «Обновить»: другой вид страницы входа (мобильный ↔ десктопный). */
    private fun reloadLogin(next: Boolean) {
        if (done) return
        if (next) attempt = (attempt + 1) % 2
        val wv = webView ?: return
        wv.settings.userAgentString = userAgentFor(this, attempt)
        statusText = if (attempt == 0) "Войдите в аккаунт VK." else "Полная версия страницы входа VK."
        wv.loadUrl(startUrl(attempt), loadHeaders)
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
