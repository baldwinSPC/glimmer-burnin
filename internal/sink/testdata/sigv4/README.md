Known-answer vectors for the SigV4 signer in ../../s3.go. The expected values
are AWS's, not computed by this project.

get-vanilla/ and post-vanilla/
  Copied unmodified (context.json, request.txt, header-signed-request.txt) from
  https://github.com/awslabs/aws-c-auth/tree/e7aab8cc40218f0cdba895c44f21b821516b8327/tests/aws-signing-test-suite/v4
  (AWS's Signature Version 4 test suite). Licence: Apache-2.0, which is on
  hack/licenses-allowed.txt. Copyright Amazon.com, Inc. or its affiliates.

s3-get-object.json
  The "Example: GET Object" from the Amazon S3 API Reference, "Authenticating
  Requests (AWS Signature Version 4): Using the Authorization header". That
  page's licence (AWS site terms) is not on the allow-list, so only the few
  values the test needs are recorded, with this citation, and none of its prose.
  The page no longer exists at its old address; the values were read from the
  2022 capture of
  https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
  at https://web.archive.org/web/2022id_/https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
