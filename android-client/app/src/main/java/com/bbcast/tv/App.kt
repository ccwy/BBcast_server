package com.bbcast.tv

import android.app.Application
import android.content.Context

class App : Application() {
    override fun onCreate() {
        super.onCreate()
        ctx = this
        Diag.init(this)
        Auth.init(this)
        Pushes.init(this)
        Remote.init(this)
    }

    companion object {
        /** 按电视系统语言生成文字（日志、没有界面的代码）；系统语言变了它的资源也跟着变 */
        lateinit var ctx: Context
            private set
    }
}
