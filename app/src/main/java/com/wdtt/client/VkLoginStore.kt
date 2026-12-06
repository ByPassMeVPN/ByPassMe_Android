package com.wdtt.client

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Log
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import org.json.JSONObject
import java.io.File
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Вход в VK для Обхода. С 02.12.2026 VK не пускает в звонки анонимно — нужен
 * аккаунт: куки сессии remixsid + p (см. go_client/creds_vkcookie.go).
 *
 * Куки шифруются ключом AES-GCM из Android Keystore и лежат в noBackupFilesDir:
 * файл читают оба процесса приложения (интерфейс и :bg, где живёт туннель),
 * в резервную копию он не попадает. Метка «VK не принял вход» — отдельный файл
 * без секретов: её ставит :bg, интерфейс показывает «войдите заново».
 */
object VkLoginStore {
    private const val TAG = "VkLoginStore"
    private const val KEY_ALIAS = "bpm_vk_login_v1"
    private const val FILE_NAME = "vk_login.bin"
    private const val REJECTED_FILE = "vk_login_rejected"
    private const val AUTO_LINK_FILE = "vk_auto_link"

    data class State(val loggedIn: Boolean = false, val rejected: Boolean = false)

    private val _state = MutableStateFlow(State())
    val state: StateFlow<State> = _state.asStateFlow()

    /** Перечитать состояние с диска (после входа, при открытии вкладки). */
    fun refresh(context: Context): State {
        val loggedIn = loadCookie(context) != null
        val rejected = loggedIn && rejectedFile(context).exists()
        return State(loggedIn, rejected).also { _state.value = it }
    }

    fun save(context: Context, cookieHeader: String): Boolean = runCatching {
        val json = JSONObject()
            .put("cookie", cookieHeader)
            .put("savedAt", System.currentTimeMillis())
            .toString()
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, key())
        val enc = cipher.doFinal(json.toByteArray(Charsets.UTF_8))
        val iv = cipher.iv
        val tmp = File(context.noBackupFilesDir, "$FILE_NAME.tmp")
        tmp.writeBytes(byteArrayOf(iv.size.toByte()) + iv + enc)
        if (!tmp.renameTo(storeFile(context))) error("rename failed")
        rejectedFile(context).delete()
        refresh(context)
        true
    }.getOrElse {
        Log.e(TAG, "save failed: ${it.message}")
        false
    }

    /** Куки «remixsid=…; p=…» или null, если входа нет / файл не читается. */
    fun loadCookie(context: Context): String? = runCatching {
        val f = storeFile(context)
        if (!f.exists()) return null
        val bytes = f.readBytes()
        val ivLen = bytes[0].toInt()
        val iv = bytes.copyOfRange(1, 1 + ivLen)
        val enc = bytes.copyOfRange(1 + ivLen, bytes.size)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, key(), GCMParameterSpec(128, iv))
        val json = JSONObject(String(cipher.doFinal(enc), Charsets.UTF_8))
        json.optString("cookie").takeIf { it.contains("remixsid=") }
    }.getOrElse {
        Log.e(TAG, "load failed: ${it.message}")
        null
    }

    fun logout(context: Context) {
        storeFile(context).delete()
        autoLinkFile(context).delete()
        rejectedFile(context).delete()
        refresh(context)
    }

    /** Вызывает :bg, когда клиент напечатал VK_COOKIE_REJECTED. */
    fun markRejected(context: Context) {
        runCatching { rejectedFile(context).writeText(System.currentTimeMillis().toString()) }
        refresh(context)
    }

    /**
     * Звонок, который клиент создал сам (вход в VK без ссылки) или которым
     * заменил «умерший»: хеш ссылки. Пишет :bg по строке VK_CALL_LINK|…,
     * интерфейс подставляет в поле, следующий запуск входит в тот же звонок.
     */
    fun autoLink(context: Context): String =
        runCatching { autoLinkFile(context).takeIf { it.exists() }?.readText()?.trim() }
            .getOrNull().orEmpty()

    fun saveAutoLink(context: Context, hash: String) {
        if (hash.isBlank() || hash.any { it.isWhitespace() || it == '|' }) return
        runCatching {
            val tmp = File(context.noBackupFilesDir, "$AUTO_LINK_FILE.tmp")
            tmp.writeText(hash)
            tmp.renameTo(autoLinkFile(context))
        }
    }

    fun clearAutoLink(context: Context) {
        runCatching { autoLinkFile(context).delete() }
    }

    private fun autoLinkFile(context: Context) = File(context.noBackupFilesDir, AUTO_LINK_FILE)
    private fun storeFile(context: Context) = File(context.noBackupFilesDir, FILE_NAME)
    private fun rejectedFile(context: Context) = File(context.noBackupFilesDir, REJECTED_FILE)

    @Synchronized
    private fun key(): SecretKey {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (ks.getKey(KEY_ALIAS, null) as? SecretKey)?.let { return it }
        val gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        gen.init(
            KeyGenParameterSpec.Builder(
                KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT
            )
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build()
        )
        return gen.generateKey()
    }
}
