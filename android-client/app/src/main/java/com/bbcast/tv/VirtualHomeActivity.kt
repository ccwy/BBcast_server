package com.bbcast.tv

import android.app.Activity
import android.app.ActivityOptions
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.os.Build
import android.graphics.drawable.GradientDrawable
import android.os.Bundle
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.GridLayout
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

/**
 * 虚拟屏的桌面。虚拟显示没有系统 Launcher，需要自己画一个：
 * 只列可启动应用，点图标通过 shell 引擎 `am start --display` 打开到虚拟屏。
 * 本 Activity 只运行在虚拟 display 上，不影响设备当前前台画面。
 */
class VirtualHomeActivity : Activity() {
    override fun attachBaseContext(base: android.content.Context) = super.attachBaseContext(Ui.fit(base))
    override fun onConfigurationChanged(newConfig: android.content.res.Configuration) {
        super.onConfigurationChanged(newConfig)
        // uiMode 在 configChanges 里，系统深浅切换时原地重建跟随（不 recreate，防闪黑屏）
        BbTheme.refresh(this) { buildUi() }
    }
    private lateinit var grid: GridLayout
    private lateinit var status: TextView

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        buildUi()
    }

    private fun buildUi() {
        window.statusBarColor = Color.TRANSPARENT
        window.navigationBarColor = Color.TRANSPARENT
        var flags = View.SYSTEM_UI_FLAG_LAYOUT_FULLSCREEN or View.SYSTEM_UI_FLAG_LAYOUT_HIDE_NAVIGATION
        // 浅色底上状态栏/导航栏要用深色图标，否则透明栏白图标看不见
        if (BbTheme.isLight(this)) {
            flags = flags or View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR
            if (android.os.Build.VERSION.SDK_INT >= 26) flags = flags or View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR
        }
        window.decorView.systemUiVisibility = flags
        window.setBackgroundDrawable(android.graphics.drawable.ColorDrawable(BbTheme.bg(this)))

        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(28), dp(20), dp(28), dp(16))
            setBackgroundColor(BbTheme.bg(this@VirtualHomeActivity))
        }
        root.addView(TextView(this).apply {
            text = getString(R.string.vhome_title)
            textSize = 26f
            setTextColor(BbTheme.text(this@VirtualHomeActivity))
            setTypeface(typeface, android.graphics.Typeface.BOLD)
        })
        status = TextView(this).apply {
            text = getString(R.string.vhome_sub)
            textSize = 13f
            setTextColor(BbTheme.muted(this@VirtualHomeActivity))
            setPadding(0, dp(4), 0, dp(14))
        }
        root.addView(status)

        // 虚拟屏宽度固定 1600px，但 dpi 跟随设备；按可用 dp 自动算列数，避免高 dpi 下第五列被裁掉
        val columns = (resources.configuration.screenWidthDp / 150).coerceIn(2, 5)
        grid = GridLayout(this).apply {
            columnCount = columns
            setPadding(0, dp(4), 0, dp(4))
        }
        root.addView(ScrollView(this).apply {
            isFillViewport = true
            addView(grid, ViewGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f))
        setContentView(root)
        renderApps()
    }

    override fun onResume() {
        super.onResume()
        if (::grid.isInitialized) renderApps()
    }

    private fun renderApps() {
        grid.removeAllViews()
        val pm = packageManager
        val intent = Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER)
        val apps = pm.queryIntentActivities(intent, 0)
            .asSequence()
            .filter { it.activityInfo.packageName != packageName }
            .distinctBy { it.activityInfo.packageName }
            .sortedBy { it.loadLabel(pm).toString().lowercase() }
            .take(40)
            .toList()
        if (apps.isEmpty()) {
            status.text = getString(R.string.vhome_no_apps)
            return
        }
        status.text = getString(R.string.vhome_status, apps.size)
        val cellWDp = ((resources.configuration.screenWidthDp - 56) / grid.columnCount).coerceAtLeast(96)
        val cellW = dp(cellWDp)
        val cellH = dp(108)
        apps.forEach { info ->
            val cell = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                gravity = Gravity.CENTER
                setPadding(dp(6), dp(8), dp(6), dp(8))
                isClickable = true
                isFocusable = true
                background = GradientDrawable().apply {
                    cornerRadius = dp(14).toFloat()
                    setColor(BbTheme.surface(this@VirtualHomeActivity))
                }
                setOnClickListener { open(info.activityInfo.packageName, info.activityInfo.name) }
            }
            val icon = try { info.loadIcon(pm) } catch (_: Exception) { null }
            cell.addView(ImageView(this).apply {
                setImageDrawable(icon)
                scaleType = ImageView.ScaleType.FIT_CENTER
            }, LinearLayout.LayoutParams(dp(42), dp(42)))
            cell.addView(TextView(this).apply {
                text = try { info.loadLabel(pm) } catch (_: Exception) { info.activityInfo.packageName }
                textSize = 12f
                setTextColor(BbTheme.text(this@VirtualHomeActivity))
                gravity = Gravity.CENTER
                maxLines = 2
                setPadding(0, dp(7), 0, 0)
            })
            grid.addView(cell, GridLayout.LayoutParams().apply {
                width = cellW
                height = cellH
                setMargins(dp(5), dp(5), dp(5), dp(5))
            })
        }
    }

    @Deprecated("虚拟屏没有系统 Launcher，返回键不能退出桌面")
    override fun onBackPressed() {
        // 留在虚拟桌面，避免虚拟屏变成黑屏
    }

    private fun open(pkg: String, cls: String) {
        val component = "$pkg/$cls"
        val intent = packageManager.getLaunchIntentForPackage(pkg)?.apply {
            setClassName(pkg, cls)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        val displayId = if (Build.VERSION.SDK_INT >= 30) {
            display?.displayId ?: -1
        } else {
            @Suppress("DEPRECATION")
            windowManager.defaultDisplay.displayId
        }
        // 优先直接启动到当前虚拟 display。VirtualHomeActivity 本身就在这个 display 上，
        // displayId 是确定的；比经控制 socket 再转发 LAUNCH 更可靠。
        if (intent != null && displayId > 0 && Build.VERSION.SDK_INT >= 26) {
            try {
                val options = ActivityOptions.makeBasic().setLaunchDisplayId(displayId)
                startActivity(intent, options.toBundle())
                return
            } catch (_: Exception) {
                // 继续走引擎 LAUNCH 兜底
            }
        }
        // 兜底：通过 shell 引擎启动到虚拟 display。
        if (VirtualScreen.openApp(component)) return
        Toast.makeText(this, getString(R.string.vhome_launch_failed, pkg), Toast.LENGTH_SHORT).show()
    }

    private fun dp(v: Int): Int = (v * resources.displayMetrics.density).toInt()
}