package com.bbcast.tv

import android.app.Activity
import android.content.Context
import android.os.Bundle
import android.view.Gravity
import android.view.View
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.TextView

/**
 * 首次引导：无障碍、安装应用、定位、遥控方式，顶部与步骤数一致的进度条。
 * 每步完成后自动打勾、焦点移到“继续”；没设好也可以“继续”跳过，主界面的状态块和提示条会标出受影响的功能。
 * 走完一次后不再自动打开，设置里的“重新引导”可以重新进入。
 */
class GuideActivity : Activity() {
    // 小屏触屏设备上整页等比缩小（Ui.fit）
    override fun attachBaseContext(base: Context) = super.attachBaseContext(Ui.fit(base))

    private var index = 0
    private lateinit var bar: LinearLayout
    private lateinit var title: TextView
    private lateinit var subtitle: TextView
    private lateinit var content: LinearLayout
    private lateinit var prev: TextView
    private lateinit var next: TextView
    private var stepView: Setup.StepView? = null
    private var remotePane: RemotePane? = null
    private var wasDone = false
    private val refresh = object : Runnable {
        override fun run() {
            render()
            content.postDelayed(this, 1000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // 手机竖屏收窄左右边距，正文不再固定 620dp（会被屏幕裁掉），改为占满可用宽度。
        val portrait = Ui.isPortrait(this)
        val padX = Ui.dp(this, if (portrait) 24f else 48f)
        val column = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            setPadding(padX, Ui.dp(context, if (portrait) 20f else 27f), padX,
                Ui.dp(context, if (portrait) 20f else 27f))
        }
        bar = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        repeat(Setup.count) {
            bar.addView(View(this), LinearLayout.LayoutParams(Ui.dp(this, 37f), Ui.dp(this, 3f)).apply {
                if (it > 0) marginStart = Ui.dp(this@GuideActivity, 6f)
            })
        }
        column.addView(bar, Ui.wrap(this))
        title = Ui.text(this, "", 24f, 0xFFF5F5F7.toInt(), bold = true)
        column.addView(title, Ui.wrap(this, top = 18f))
        subtitle = Ui.text(this, "", 11f, 0xFF8E8E93.toInt())
        column.addView(subtitle, Ui.wrap(this, top = 4f))
        content = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        column.addView(content, LinearLayout.LayoutParams(
            if (portrait) LinearLayout.LayoutParams.MATCH_PARENT else Ui.dp(this, 620f), 0, 1f))
        prev = Ui.button(this, getString(R.string.btn_prev)) { show(index - 1) }
        next = Ui.button(this, "") { if (index == Setup.count - 1) done() else show(index + 1) }
        column.addView(LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(prev)
            addView(next, Ui.wrap(this@GuideActivity, start = 10f))
        }, Ui.wrap(this))
        // 获得焦点的按钮放大 4%，贴边的按钮会被父布局裁掉一截
        content.clipChildren = false
        column.clipChildren = false
        setContentView(FrameLayout(this).apply {
            setBackgroundResource(R.drawable.bg_screen)
            addView(column, FrameLayout.LayoutParams(FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.MATCH_PARENT))
        })
        show(savedInstanceState?.getInt(KEY_STEP, 0) ?: 0)
    }

    override fun onSaveInstanceState(outState: Bundle) {
        outState.putInt(KEY_STEP, index)
        super.onSaveInstanceState(outState)
    }

    override fun onResume() {
        super.onResume()
        refresh.run()
    }

    override fun onPause() {
        content.removeCallbacks(refresh)
        super.onPause()
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        for (i in permissions.indices) {
            if (grantResults.getOrNull(i) != android.content.pm.PackageManager.PERMISSION_GRANTED) {
                Diag.log("[权限] ${Perms.labelOf(permissions[i])} 未授权（用户拒绝）")
            }
        }
        render()
    }

    @Deprecated("Activity 的返回键回调")
    override fun onBackPressed() {
        if (index > 0) show(index - 1) else super.onBackPressed()
    }

    private fun show(i: Int) {
        index = i
        content.removeAllViews()
        stepView = null
        remotePane = null
        if (i < Setup.count - 1) {
            val step = Setup.step(i)
            title.text = getString(step.title)
            subtitle.text = getString(R.string.g_step, i + 1, Setup.count)
            stepView = Setup.StepView(this, content, step)
            wasDone = step.done(this)
        } else {
            title.text = getString(R.string.g_remote_title)
            subtitle.text = getString(R.string.g_remote_sub)
            remotePane = RemotePane(this, content) { startActivity(SettingsActivity.page(this, SettingsActivity.Page.IRCC)) }
            // 在线升级会访问外网，引导最后一步说明，可以在“关于”里关掉
            wasDone = true
        }
        prev.visibility = if (i > 0) View.VISIBLE else View.GONE
        next.text = getString(if (i == Setup.count - 1) R.string.btn_done else R.string.btn_continue)
        render()
        // 没设好时焦点放在去设置的按钮上，设好了放在“继续”
        // FOCUSABLES_ALL：触屏设备处在触摸模式时 getFocusables 返回空
        val first = ArrayList<View>().also { content.addFocusables(it, View.FOCUS_DOWN, View.FOCUSABLES_ALL) }.firstOrNull()
        if (!wasDone && first != null) first.requestFocus() else next.requestFocus()
    }

    private fun render() {
        stepView?.render()
        remotePane?.render()
        for (i in 0 until bar.childCount) {
            // 最后一步（遥控方式）没有“没设好”，到过才算
            val done = if (i == Setup.count - 1) index == i else Setup.step(i).done(this)
            val color = when {
                i == index -> 0xFF2997FF.toInt()
                done -> 0xFFF5F5F7.toInt()
                else -> 0xFF48484A.toInt()
            }
            // 颜色变了才换，避免每秒重绘
            val segment = bar.getChildAt(i)
            if (segment.tag == color) continue
            segment.tag = color
            segment.background = android.graphics.drawable.GradientDrawable().apply {
                cornerRadius = Ui.dp(this@GuideActivity, 2f).toFloat()
                setColor(color)
            }
        }
        // 这一步刚设好（比如从系统设置页回来）：自动打勾，焦点移到“继续”
        val doneNow = index == Setup.count - 1 || Setup.step(index).done(this)
        if (doneNow && !wasDone) next.requestFocus()
        wasDone = doneNow
    }

    private fun done() {
        prefs(this).edit().putBoolean("guided", true).apply()
        finish()
    }

    companion object {
        private const val KEY_STEP = "guide_step"

        /** 还没走过引导：主界面启动时打开它 */
        fun needed(ctx: Context) = !prefs(ctx).getBoolean("guided", false)

        private fun prefs(ctx: Context) = ctx.getSharedPreferences("bbcast", Context.MODE_PRIVATE)
    }
}
