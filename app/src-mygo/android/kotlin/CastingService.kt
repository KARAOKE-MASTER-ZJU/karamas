package dev.mygo

import android.annotation.SuppressLint
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.Bundle
import android.os.IBinder
import android.os.PowerManager
import android.os.ResultReceiver
import android.util.Log
import androidx.core.app.ServiceCompat

/** 投屏期间的前台服务。播放调度由 Go 会话负责，这里只管理通知和锁屏后的 CPU 唤醒。 */
class CastingService : Service() {
    private var wakeLock: PowerManager.WakeLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        getSystemService(NotificationManager::class.java)
            .createNotificationChannel(NotificationChannel(CHANNEL, "后台投屏", NotificationManager.IMPORTANCE_LOW))
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent == null) {
            stopSelf(startId)
            return START_NOT_STICKY
        }
        @Suppress("DEPRECATION")
        val result = if (Build.VERSION.SDK_INT >= 33) intent.getParcelableExtra(EXTRA_RESULT, ResultReceiver::class.java)
        else intent.getParcelableExtra(EXTRA_RESULT)
        try {
            val type = if (Build.VERSION.SDK_INT >= 29) ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK else 0
            ServiceCompat.startForeground(this, 1, notification(intent.getStringExtra(EXTRA_ROOM).orEmpty()), type)
            keepAwake()
            result?.send(0, Bundle())
        } catch (error: Exception) {
            Log.e("CASTING_SERVICE", "无法启动投屏前台服务", error)
            result?.send(1, Bundle().apply { putString("error", error.message) })
            stopSelf(startId)
        }
        // 不保存旧房间，也不在进程被终止后自动重启空会话。
        return START_NOT_STICKY
    }

    private fun notification(room: String): Notification {
        val open = PendingIntent.getActivity(
            this, 0,
            Intent(this, MyGoActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(android.R.drawable.ic_media_play)
            .setContentTitle(applicationInfo.loadLabel(packageManager))
            .setContentText("房间 $room 正在投屏，点此返回应用")
            .setContentIntent(open)
            .setCategory(Notification.CATEGORY_TRANSPORT)
            .setOnlyAlertOnce(true)
            .setOngoing(true)
            .apply { if (Build.VERSION.SDK_INT >= 31) setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE) }
            .build()
    }

    // 只在投屏会话存续期间持有，停止服务时释放。
    @SuppressLint("WakelockTimeout")
    private fun keepAwake() {
        if (wakeLock != null) return
        wakeLock = getSystemService(PowerManager::class.java)
            .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "karamas:casting")
            .apply { acquire() }
    }

    override fun onDestroy() {
        wakeLock?.release()
        wakeLock = null
        super.onDestroy()
    }

    companion object {
        private const val CHANNEL = "casting"
        const val EXTRA_ROOM = "roomId"
        const val EXTRA_RESULT = "result"
    }
}
