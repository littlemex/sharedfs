# What the access-point controller assumes of S3 Files

The controller's tests run against a fake. These are the behaviours that the fake and the recommended rights rest on.
Rows 4 and 5 were also seen with the condition of row 8. Check them on real AWS before a release; the last column is what was seen on 2026-12-31 (us-west-2).

| # | Ask | The controller needs | Seen |
|---|---|---|---|
| 1 | `CreateAccessPoint` with a `Name` tag, then `ListAccessPoints` of the file system | `name` in the list is the `Name` tag: that is how one made and not recorded is found again | yes, at once |
| 2 | The same `clientToken` again while the access point exists, with the same or another root | no second access point | `ConflictException` naming the first one; it does not answer with it |
| 3 | The same `clientToken` after the access point is deleted | (nothing: a request is not reused) | a new access point is made |
| 4 | With the narrowed rights below: create without the share tag | refused | `AccessDeniedException` on `s3files:TagResource` |
| 5 | With them: create with the share tag | allowed | yes |
| 6 | With them: delete an access point that has no share tag | refused | `AccessDeniedException` on `s3files:DeleteAccessPoint` |
| 7 | With them: delete one that has it | allowed | yes |
| 8 | With them: tag an access point that has no share tag, then delete it | refused at the first call | `AccessDeniedException` on `s3files:TagResource`; without the `s3files:CreateAction` condition both calls succeed |

The rights tried for 4 to 8 (narrow `Resource` to your file systems and their access points):

```json
{"Effect": "Allow", "Action": ["s3files:GetAccessPoint", "s3files:ListAccessPoints"], "Resource": "*"},
{"Effect": "Allow", "Action": ["s3files:CreateAccessPoint"], "Resource": "*",
 "Condition": {"Null": {"aws:RequestTag/sharedfs.io/share-uid": "false"}}},
{"Effect": "Allow", "Action": ["s3files:TagResource"], "Resource": "*",
 "Condition": {"Null": {"aws:RequestTag/sharedfs.io/share-uid": "false"},
               "StringEquals": {"s3files:CreateAction": "CreateAccessPoint"}}},
{"Effect": "Allow", "Action": ["s3files:DeleteAccessPoint"], "Resource": "*",
 "Condition": {"Null": {"aws:ResourceTag/sharedfs.io/share-uid": "false"}}}
```

Not covered here: mounting (release gates 1 to 5 of the design), and whether rows 1 and 2 hold while the list lags.
