package dev.mygo

import android.app.Activity
import android.app.Presentation
import android.content.Context
import android.content.res.Configuration
import android.graphics.Color
import android.graphics.drawable.ColorDrawable
import android.hardware.display.DisplayManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.util.TypedValue
import android.view.Display
import android.view.Gravity
import android.view.ViewGroup
import android.view.WindowManager
import android.widget.FrameLayout
import android.widget.TextView
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import org.json.JSONObject

/** 把播放文档的网页视图移到外接屏，原窗口留在 Activity 里，等待移回。 */
internal class PlaybackPresentation {
    private class Session(val window: WebWindow, var dialog: Presentation)

    private var session: Session? = null
    private var turn: PhoneTurn? = null

    private val handler = Handler(Looper.getMainLooper())
    private val identifyEnd = Runnable { endIdentify() }
    /** 收起各块屏幕上编号的操作。 */
    private var labels = emptyList<() -> Unit>()
    private var identified: (() -> Unit)? = null

    fun displays(activity: Activity): List<Display> {
        @Suppress("DEPRECATION")
        val current = activity.windowManager.defaultDisplay.displayId
        return activity.getSystemService(DisplayManager::class.java)
            .getDisplays(DisplayManager.DISPLAY_CATEGORY_PRESENTATION)
            .filter { it.isValid && it.displayId != current }
    }

    private fun id(display: Display) = "screen:${display.displayId}"

    fun describe(display: Display): JSONObject = display.mode.let { mode ->
        JSONObject()
            .put("id", id(display))
            .put("name", display.name)
            .put("width", mode.physicalWidth)
            .put("height", mode.physicalHeight)
    }

    private fun find(activity: Activity, output: String) = displays(activity).firstOrNull { id(it) == output }

    private fun landscape(display: Display) = display.mode.let { it.physicalWidth >= it.physicalHeight }

    /** 收起屏幕编号，投到 [output] 需要手机横一下时显示加载页，随后依次调用 [turnPhone] 和 [uncover]。 */
    fun cover(activity: Activity, output: String) {
        // 编号占着屏幕时画面投不上去，系统也不通知投屏软件。
        endIdentify()
        // 更早的系统不通知投屏软件，它自己查看手机方向，手机转回竖屏后虚拟屏也会跟着转回去。
        if (Build.VERSION.SDK_INT < 34) return
        if (activity.resources.configuration.orientation != Configuration.ORIENTATION_PORTRAIT) return
        if (find(activity, output)?.let(::landscape) ?: true) return
        turn = PhoneTurn(activity)
    }

    /** 显示着加载页时把手机横过来，等 [output] 变成横屏后调用 [done]。 */
    fun turnPhone(activity: Activity, output: String, done: () -> Unit) {
        val turn = turn ?: return done()
        turn.start({ find(activity, output)?.let(::landscape) ?: true }, done)
    }

    /** 手机转回竖屏、加载页收起后调用 [done]。 */
    fun uncover(done: () -> Unit) {
        val turn = turn ?: return done()
        this.turn = null
        turn.end(done)
    }

    fun present(activity: Activity, window: WebWindow, output: String) {
        val display = find(activity, output) ?: throw failure("所选屏幕已变化，请刷新屏幕列表。")
        val previous = session
        // 切换屏幕时先解除旧屏的关闭回调，避免把画面移回。
        previous?.dialog?.setOnDismissListener(null)
        val dialog = Presentation(activity, display, android.R.style.Theme_Black_NoTitleBar_Fullscreen)
        session = Session(window, dialog)
        (window.web.parent as? ViewGroup)?.removeView(window.web)
        dialog.setContentView(Stage(dialog.context).apply { addView(window.web) })
        dialog.setOnDismissListener {
            if (session?.dialog === dialog) {
                close()
                PluginHost.emit(KaramasPlugin.ID, "playbackReturned")
            }
        }
        try {
            checkNotNull(dialog.window).addFlags(
                WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON or WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE,
            )
            dialog.show()
            dialog.window?.let {
                WindowCompat.getInsetsController(it, it.decorView).hide(WindowInsetsCompat.Type.systemBars())
            }
        } catch (error: Exception) {
            close()
            throw error
        } finally {
            // 画面已离开旧屏，切换失败时也要收起，否则旧屏一直黑着。
            previous?.dialog?.dismiss()
        }
    }

    /** 把画面移回应用，返回此前是否在外接屏上。 */
    fun close(): Boolean {
        val session = session ?: return false
        this.session = null
        val web = session.window.web
        (web.parent as? ViewGroup)?.removeView(web)
        (session.window.view as ViewGroup).addView(web, 0, matchParent())
        session.window.insetsChanged()
        session.dialog.setOnDismissListener(null)
        session.dialog.dismiss()
        return true
    }

    /** 在每块屏幕的左上角显示编号，三秒后消失。 */
    fun identify(activity: Activity, ids: List<String>, done: () -> Unit) {
        if (labels.isNotEmpty()) throw failure("正在识别屏幕，请稍后再试。")
        val displays = displays(activity)
        if (ids.isEmpty() || ids != displays.map(::id)) throw failure("屏幕已变化，请刷新屏幕列表后重试。")
        try {
            displays.forEachIndexed { index, display -> labels += label(activity, display, index + 1) }
        } catch (error: Exception) {
            endIdentify()
            throw error
        }
        identified = done
        handler.postDelayed(identifyEnd, IDENTIFY_MS)
    }

    /** 收起编号，页面销毁时提前调用。 */
    fun endIdentify() {
        handler.removeCallbacks(identifyEnd)
        labels.forEach { it() }
        labels = emptyList()
        identified?.invoke()
        identified = null
    }

    /** 在 [display] 的左上角显示编号，返回收起它的操作。 */
    private fun label(activity: Activity, display: Display, number: Int): () -> Unit {
        val playing = session?.dialog?.takeIf { it.display.displayId == display.displayId }
        val dialog = playing ?: Presentation(activity, display, android.R.style.Theme_Material_Dialog_NoActionBar)
        val density = dialog.resources.displayMetrics.density
        val size = (160 * density).toInt()
        val margin = (24 * density).toInt()
        val background = ColorDrawable(Color.rgb(27, 28, 32))
        val label = TextView(dialog.context).apply {
            text = "$number"
            gravity = Gravity.CENTER
            setTextColor(Color.rgb(230, 231, 235))
            setTextSize(TypedValue.COMPLEX_UNIT_DIP, 80f)
        }
        // 较新的 Android 上，一块外接屏只能有一个 Presentation，正在播放的屏幕直接把编号画在画面上。
        if (playing != null) {
            label.background = background
            val layout = FrameLayout.LayoutParams(size, size, Gravity.TOP or Gravity.START)
            layout.setMargins(margin, margin, 0, 0)
            playing.addContentView(label, layout)
            return { (label.parent as? ViewGroup)?.removeView(label) }
        }
        dialog.setContentView(label)
        checkNotNull(dialog.window).apply {
            setBackgroundDrawable(background)
            clearFlags(WindowManager.LayoutParams.FLAG_DIM_BEHIND)
            addFlags(WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE)
            attributes = attributes.apply {
                gravity = Gravity.TOP or Gravity.START
                width = size
                height = size
                x = margin
                y = margin
            }
        }
        dialog.show()
        return dialog::dismiss
    }

    /** 铺满外接屏。网页视图的边距按手机的系统栏计算，在这里忽略。 */
    private class Stage(context: Context) : FrameLayout(context) {
        override fun generateDefaultLayoutParams() = matchParent()

        override fun onMeasure(width: Int, height: Int) {
            setMeasuredDimension(MeasureSpec.getSize(width), MeasureSpec.getSize(height))
            for (i in 0 until childCount) {
                getChildAt(i).measure(
                    MeasureSpec.makeMeasureSpec(measuredWidth, MeasureSpec.EXACTLY),
                    MeasureSpec.makeMeasureSpec(measuredHeight, MeasureSpec.EXACTLY),
                )
            }
        }

        override fun onLayout(changed: Boolean, left: Int, top: Int, right: Int, bottom: Int) {
            for (i in 0 until childCount) getChildAt(i).layout(0, 0, right - left, bottom - top)
        }
    }

    private companion object {
        const val IDENTIFY_MS = 3_000L
        fun matchParent() =
            FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT)
    }
}
