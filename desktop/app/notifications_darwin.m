#import <Foundation/Foundation.h>
#import <UserNotifications/UserNotifications.h>
#import <dispatch/dispatch.h>

@interface FlowsNotificationDelegate : NSObject <UNUserNotificationCenterDelegate>
@end

@implementation FlowsNotificationDelegate
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
                              willPresentNotification:(UNNotification *)notification
                                withCompletionHandler:(void (^)(UNNotificationPresentationOptions))completionHandler {
    completionHandler(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionList | UNNotificationPresentationOptionSound);
}
@end

static FlowsNotificationDelegate *flowsNotificationDelegate;

static UNUserNotificationCenter *flowsNotificationCenter(void) {
    UNUserNotificationCenter *center = [UNUserNotificationCenter currentNotificationCenter];
    if (flowsNotificationDelegate == nil) {
        flowsNotificationDelegate = [FlowsNotificationDelegate new];
    }
    center.delegate = flowsNotificationDelegate;
    return center;
}

void flows_notifications_request_permission(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        [flowsNotificationCenter() requestAuthorizationWithOptions:(UNAuthorizationOptionAlert | UNAuthorizationOptionSound)
                                                 completionHandler:^(BOOL granted, NSError *error) {
            (void)granted;
            (void)error;
        }];
    });
}

void flows_notifications_show(const char *title, const char *body, const char *deep_link, int sound) {
    NSString *notificationTitle = title ? [NSString stringWithUTF8String:title] : @"Flows";
    NSString *notificationBody = body ? [NSString stringWithUTF8String:body] : @"";
    NSString *link = deep_link ? [NSString stringWithUTF8String:deep_link] : @"";
    dispatch_async(dispatch_get_main_queue(), ^{
        UNMutableNotificationContent *content = [UNMutableNotificationContent new];
        content.title = notificationTitle;
        content.body = notificationBody;
        content.userInfo = @{ @"deep_link": link };
        if (sound) content.sound = [UNNotificationSound defaultSound];
        NSString *identifier = NSUUID.UUID.UUIDString;
        UNNotificationRequest *request = [UNNotificationRequest requestWithIdentifier:identifier
                                                                               content:content
                                                                               trigger:nil];
        [flowsNotificationCenter() addNotificationRequest:request withCompletionHandler:^(NSError *error) {
            (void)error;
        }];
    });
}
