package dev.mygo

import android.app.Activity
import android.content.Context
import android.content.pm.ActivityInfo
import android.content.res.ColorStateList
import android.graphics.Color
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.Gravity
import android.view.ViewGroup
import android.view.WindowManager
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat

/**
 * 画面投到竖着的虚拟屏时，让手机短暂横过来，期间用加载页盖住应用。创建时加载页就会显示，用完须调用 [end]。
 *
 * 投屏软件的虚拟屏跟随手机方向，手机竖着时它也是竖的，视频只占一小条。画面占住这块屏以后，系统不再把手机的
 * 方向变化通知给投屏软件，所以只要画面投上去时横着就行，之后转回竖屏，虚拟屏仍是横的。
 */
internal class PhoneTurn(private val activity: Activity) {
    private val handler = Handler(Looper.getMainLooper())
    private val decor = activity.window.decorView as ViewGroup
    private val bars = WindowCompat.getInsetsController(activity.window, decor)
    private val orientation = activity.requestedOrientation
    private val animation = activity.window.attributes.rotationAnimation
    private val cover = Cover(activity)
    private var turned = false

    init {
        // 加载页自己抵消旋转，不需要系统的旋转动画。
        animateRotation(WindowManager.LayoutParams.ROTATION_ANIMATION_JUMPCUT)
        bars.hide(WindowInsetsCompat.Type.systemBars())
        decor.addView(cover, ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT)
    }

    /** 把手机横过来，[ready] 成立或等待超时后调用 [done]。 */
    fun start(ready: () -> Boolean, done: () -> Unit) {
        turned = true
        activity.requestedOrientation = ActivityInfo.SCREEN_ORIENTATION_LANDSCAPE
        waitFor(ready, done)
    }

    /** 让手机恢复原来的方向，收起加载页后调用 [done]。 */
    fun end(done: () -> Unit) {
        // 画面在虚拟屏上显示出来以后，系统才停止通知投屏软件。
        handler.postDelayed({
            activity.requestedOrientation = orientation
            bars.show(WindowInsetsCompat.Type.systemBars())
            waitFor({ cover.height >= cover.width }) {
                // 等加载页下面的网页按竖屏重新排好。
                handler.postDelayed({
                    decor.removeView(cover)
                    animateRotation(animation)
                    done()
                }, LAYOUT_MS)
            }
        }, if (turned) PRESENT_MS else 0)
    }

    private fun waitFor(ready: () -> Boolean, done: () -> Unit) {
        val deadline = SystemClock.elapsedRealtime() + TURN_MS
        val check = object : Runnable {
            override fun run() {
                if (!ready() && SystemClock.elapsedRealtime() < deadline) handler.postDelayed(this, 50) else done()
            }
        }
        check.run()
    }

    private fun animateRotation(animation: Int) {
        activity.window.attributes = activity.window.attributes.apply { rotationAnimation = animation }
    }

    private class Cover(context: Context) : FrameLayout(context) {
        private val upright by lazy { display.rotation }

        private val content = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            val color = Color.rgb(230, 231, 235)
            addView(ProgressBar(context).apply { indeterminateTintList = ColorStateList.valueOf(color) })
            addView(TextView(context).apply {
                text = "正在投到另一个显示器…"
                textSize = 16f
                setTextColor(color)
                setPadding(0, (16 * resources.displayMetrics.density).toInt(), 0, 0)
            })
        }

        init {
            setBackgroundColor(Color.rgb(27, 28, 32))
            // 挡住下面页面的点击。
            isClickable = true
            addView(content, LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT, Gravity.CENTER))
        }

        override fun onLayout(changed: Boolean, left: Int, top: Int, right: Int, bottom: Int) {
            super.onLayout(changed, left, top, right, bottom)
            // 手机仍竖拿在手里，内容反着转回来，看上去没有动。
            content.rotation = (upright - display.rotation) * 90f
        }
    }

    private companion object {
        const val TURN_MS = 2_000L
        const val PRESENT_MS = 500L
        const val LAYOUT_MS = 200L
    }
}
