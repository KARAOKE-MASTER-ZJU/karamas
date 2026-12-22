package dev.mygo

import android.content.pm.ActivityInfo
import android.net.Uri
import android.os.Message
import android.view.View
import android.view.ViewGroup
import android.webkit.ConsoleMessage
import android.webkit.GeolocationPermissions
import android.webkit.PermissionRequest
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebView
import android.widget.FrameLayout
import androidx.activity.ComponentActivity
import androidx.activity.OnBackPressedCallback
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat

/** 接管网页视频的全屏视图，MyGO 没有处理；其他浏览器事件仍交给 MyGO。 */
internal class VideoFullscreenClient(private val delegate: WebChromeClient) : WebChromeClient() {
    private var exit: (() -> Unit)? = null

    override fun onShowCustomView(view: View, callback: CustomViewCallback) {
        val activity = PluginHost.activity as? ComponentActivity
        if (exit != null || activity == null) {
            callback.onCustomViewHidden()
            return
        }
        val decor = activity.window.decorView as ViewGroup
        val bars = WindowCompat.getInsetsController(activity.window, decor)
        val insets = ViewCompat.getRootWindowInsets(decor)
        val visible = listOf(WindowInsetsCompat.Type.statusBars(), WindowInsetsCompat.Type.navigationBars())
            .filter { insets?.isVisible(it) ?: true }
        val orientation = activity.requestedOrientation
        val behavior = bars.systemBarsBehavior
        val back = object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() = onHideCustomView()
        }
        exit = {
            back.remove()
            (view.parent as? ViewGroup)?.removeView(view)
            activity.requestedOrientation = orientation
            bars.systemBarsBehavior = behavior
            visible.forEach(bars::show)
            callback.onCustomViewHidden()
            ViewCompat.requestApplyInsets(decor)
        }
        decor.addView(
            view,
            FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT),
        )
        // 最后注册，优先于页面返回。
        activity.onBackPressedDispatcher.addCallback(activity, back)
        activity.requestedOrientation = ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
        bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
        bars.hide(WindowInsetsCompat.Type.systemBars())
        view.requestFocus()
    }

    override fun onHideCustomView() {
        val restore = exit ?: return
        exit = null
        restore()
    }

    override fun onReceivedTitle(view: WebView, title: String?) = delegate.onReceivedTitle(view, title)

    override fun onConsoleMessage(message: ConsoleMessage) = delegate.onConsoleMessage(message)

    override fun onCreateWindow(view: WebView, dialog: Boolean, gesture: Boolean, message: Message) =
        delegate.onCreateWindow(view, dialog, gesture, message)

    override fun onCloseWindow(window: WebView) = delegate.onCloseWindow(window)

    override fun onPermissionRequest(request: PermissionRequest) = delegate.onPermissionRequest(request)

    override fun onGeolocationPermissionsShowPrompt(origin: String, callback: GeolocationPermissions.Callback) =
        delegate.onGeolocationPermissionsShowPrompt(origin, callback)

    override fun onShowFileChooser(view: WebView, callback: ValueCallback<Array<Uri>>, params: FileChooserParams) =
        delegate.onShowFileChooser(view, callback, params)
}
