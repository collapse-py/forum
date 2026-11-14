package com.forum.app;

import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.os.Build;
import android.os.Bundle;

import com.getcapacitor.BridgeActivity;

public class MainActivity extends BridgeActivity {
    @Override
    public void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        // 推播要在背景／結束狀態下顯示，Android 8 以上必須先有 notification
        // channel。這個 channel 的 id 必須與 AndroidManifest 的
        // default_notification_channel_id、以及後端 forum/push/push.go 送出的
        // "forum_notifications" 一致，否則推播會掉進系統預設 channel 而無法調整。
        createNotificationChannel();
    }

    // IMPORTANCE_HIGH 讓通知以 heads-up 形式彈出（與後端 priority: HIGH 對齊）。
    // 使用者仍可進入系統設定調整這個 channel，因此這裡只是預設值。
    private void createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            String channelId = getString(R.string.forum_notification_channel_id);
            String channelName = getString(R.string.forum_notification_channel_name);
            NotificationChannel channel = new NotificationChannel(
                channelId, channelName, NotificationManager.IMPORTANCE_HIGH);
            channel.setDescription(getString(R.string.forum_notification_channel_description));
            NotificationManager manager = getSystemService(NotificationManager.class);
            if (manager != null) {
                manager.createNotificationChannel(channel);
            }
        }
    }
}